//! A Markdown image source is an opaque key. Only the document owner in
//! SQLite supplies a validated image hash or legacy source coordinates.
pub mod import;
mod render;
pub mod store;
pub use render::Pages;

use crate::{missing, App, Reply};
use anyhow::{Context, Result};
use axum::{
    extract::{Path, State},
    http::header,
    response::IntoResponse,
};
use rusqlite::{params, Connection, OptionalExtension, Transaction};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use std::collections::BTreeMap;

#[derive(Deserialize, Serialize, Debug, PartialEq)]
struct Geometry {
    page: u32,
    bbox: [u32; 4],
    page_width: u32,
    page_height: u32,
    angle: f64,
    #[serde(skip_serializing_if = "Option::is_none")]
    polygon: Option<Vec<[i32; 2]>>,
}

impl Geometry {
    fn valid(&self) -> bool {
        let [left, top, right, bottom] = self.bbox;
        self.page != 0
            && self.angle.abs() <= 360.0
            && left < right
            && right <= self.page_width
            && self.page_width <= 100_000
            && top < bottom
            && bottom <= self.page_height
            && self.page_height <= 100_000
            && self.polygon.as_ref().is_none_or(|points| {
                (3..=4096).contains(&points.len())
                    && points
                        .iter()
                        .all(|&[x, y]| x.unsigned_abs() <= 200_000 && y.unsigned_abs() <= 200_000)
            })
    }
}

pub struct Crop {
    pub(crate) src: String,
    pub(crate) sha256: Option<String>,
    geometry: Geometry,
}

impl Crop {
    pub(crate) fn recognized(
        src: String,
        hash: String,
        page: u32,
        bbox: [i32; 4],
        size: [i32; 2],
        angle: f64,
    ) -> Result<Self> {
        let geometry = Geometry {
            page,
            bbox: bbox.map(|n| n as u32),
            page_width: size[0].try_into()?,
            page_height: size[1].try_into()?,
            angle,
            polygon: None,
        };
        anyhow::ensure!(geometry.valid(), "Invalid recognized figure geometry");
        Ok(Self {
            src,
            sha256: Some(hash),
            geometry,
        })
    }

    pub(crate) fn page(&self) -> u32 {
        self.geometry.page
    }
}

// Validate each figure independently. A malformed reference must not discard
// the rest of the OCR response or turn into a path to an unrelated file.
pub fn parse(markdown: &str, images: BTreeMap<String, Value>) -> Vec<Crop> {
    images
        .into_iter()
        .filter_map(|(src, value)| {
            if src.len() > 256
                || !src.starts_with("imgs/")
                || !src.ends_with(".png")
                || src.contains("..")
                || !markdown.contains(&src)
            {
                return None;
            }
            let geometry: Geometry = serde_json::from_value(value).ok()?;
            geometry.valid().then_some(Crop {
                src,
                geometry,
                sha256: None,
            })
        })
        .collect()
}

pub fn insert(tx: &Transaction, id: i64, stage_page: Option<u32>, crops: Vec<Crop>) -> Result<()> {
    let mut stmt = tx.prepare(
        "INSERT INTO document_images(document_id,stage_page,src,geometry,sha256) VALUES(?,?,?,?,?)",
    )?;
    for mut crop in crops {
        crop.geometry.page = crop
            .geometry
            .page
            .checked_add(stage_page.unwrap_or_default())
            .context("Invalid page offset")?;
        stmt.execute(params![
            id,
            stage_page,
            crop.src,
            serde_json::to_string(&crop.geometry)?,
            crop.sha256
        ])?;
    }
    Ok(())
}

pub fn publish(tx: &Transaction, id: i64, changed: bool) -> Result<()> {
    // An older AI service can return identical Markdown without attachments.
    // Preserve live images in that case, and retire them on any replacement.
    if changed || tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM document_images WHERE document_id=? AND stage_page IS NOT NULL)",
        [id], |r| r.get::<_,bool>(0)
    )? {
        tx.execute("DELETE FROM document_images WHERE document_id=? AND stage_page IS NULL", [id])?;
        tx.execute("UPDATE document_images SET stage_page=NULL WHERE document_id=? AND stage_page IS NOT NULL", [id])?;
    }
    Ok(())
}

pub fn manifest(c: &Connection, id: i64) -> Result<Value> {
    // A page can move without changing any of its image IDs. Repeated
    // sources must still resolve in the current physical reading order.
    let mut stmt = c.prepare_cached(
        "SELECT id,src,
           json_extract(geometry,'$.bbox[2]') - json_extract(geometry,'$.bbox[0]'),
           json_extract(geometry,'$.bbox[3]') - json_extract(geometry,'$.bbox[1]'),
           json_extract(geometry,'$.page')
         FROM document_images
         WHERE document_id=? AND stage_page IS NULL ORDER BY json_extract(geometry,'$.page'),id",
    )?;
    let rows = stmt.query_map([id], |r| {
        Ok(json!({
            "id": r.get::<_,i64>(0)?, "src": r.get::<_,String>(1)?,
            "width": r.get::<_,u32>(2)?, "height": r.get::<_,u32>(3)?,
            "page": r.get::<_,u32>(4)?
        }))
    })?;
    Ok(Value::Array(rows.collect::<rusqlite::Result<_>>()?))
}

fn read(
    c: &Connection,
    id: i64,
    image_id: i64,
) -> Result<Option<(String, Geometry, Option<String>)>> {
    let row = c.query_row(
        "SELECT d.path, i.geometry, i.sha256 FROM document_images i JOIN documents d ON d.id=i.document_id
         WHERE i.document_id=? AND i.id=? AND i.stage_page IS NULL",
        [id, image_id],
        |r| Ok((r.get::<_,String>(0)?, r.get::<_,String>(1)?, r.get(2)?)),
    ).optional()?;
    Ok(row.and_then(|(path, raw, hash)| {
        let geometry: Geometry = serde_json::from_str(&raw).ok()?;
        geometry.valid().then_some((path, geometry, hash))
    }))
}

pub async fn get(State(app): State<App>, Path((id, image_id)): Path<(i64, i64)>) -> Reply {
    let permit = app
        .render
        .clone()
        .acquire_owned()
        .await
        .context("renderer")?;
    let (path, geometry, hash) = app
        .db(move |c| read(c, id, image_id))
        .await?
        .ok_or_else(missing)?;
    if let Some(hash) = hash {
        let root = app.dir.clone();
        // Verify before serving. The original is still a fallback if a disk
        // file was damaged or manually removed outside Loom.
        match tokio::task::spawn_blocking(move || store::load(&root, &hash))
            .await
            .context("image reader")?
        {
            Ok(bytes) => return Ok(([(header::CONTENT_TYPE, "image/png")], bytes).into_response()),
            Err(e) => {
                eprintln!("Stored image {image_id} unavailable, rendering from original: {e:#}")
            }
        }
    }
    let png = app.image_pages.figure(path, geometry, permit).await?;
    Ok(([(header::CONTENT_TYPE, "image/png")], png).into_response())
}
