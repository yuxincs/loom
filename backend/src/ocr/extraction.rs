//! Pages are assembled in reading order. One anonymous file bounds the RAM
//! used by distinct PNGs until the durable image reservation can be made.
use super::{pages, Checkpoint, Ocr, PageCorrection, PageCorrections, PageRanges};
use crate::images::{store::Batch, Crop};
use anyhow::{ensure, Context, Result};
use rusqlite::Connection;
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeMap, HashSet},
    fs::File,
    io::{Read, Seek, Write},
    path::Path,
};

#[derive(Default)]
pub(super) struct Extraction {
    pdf: bool,
    markdown: String,
    pub(super) page_ranges: Vec<pages::PageRange>,
    pub(super) page_corrections: Vec<PageCorrection>,
    crops: Vec<Crop>,
    spool: Option<File>,
    sizes: BTreeMap<String, usize>,
}

impl Extraction {
    pub(super) fn new(pdf: bool) -> Self {
        Self {
            pdf,
            ..Self::default()
        }
    }

    pub(super) fn push_page(&mut self, text: &str) {
        pages::push_page(&mut self.markdown, &mut self.page_ranges, text, "\n\n");
    }

    pub(super) fn figure(
        &mut self,
        page: u32,
        order: usize,
        bbox: [i32; 4],
        size: [i32; 2],
        png: Vec<u8>,
    ) -> Result<String> {
        let hash = format!("{:x}", Sha256::digest(&png));
        let [x0, y0, x1, y1] = bbox;
        let id = if self.pdf {
            format!("input_page_{page:03}")
        } else {
            "input".to_owned()
        };
        let src = format!("imgs/{id}/{order:03}_img_in_image_box_{x0}_{y0}_{x1}_{y1}.png");
        let angle = self
            .page_corrections
            .iter()
            .find(|c| c.page == page)
            .map_or(0.0, |c| -f64::from(c.clockwise) - f64::from(c.deskew));
        self.crops.push(Crop::recognized(
            src.clone(),
            hash.clone(),
            page,
            bbox,
            size,
            angle,
        )?);
        if let std::collections::btree_map::Entry::Vacant(slot) = self.sizes.entry(hash) {
            let file = match &mut self.spool {
                Some(file) => file,
                slot => slot.insert(tempfile::tempfile()?),
            };
            file.write_all(&png)?;
            slot.insert(png.len());
        }
        Ok(src)
    }

    pub(super) fn checkpoint(
        self,
        c: &mut Connection,
        dir: &Path,
        pages: u32,
    ) -> Result<Checkpoint> {
        ensure!(!self.markdown.trim().is_empty(), "No readable OCR content");
        let page_ranges = PageRanges(Some(self.page_ranges));
        page_ranges.validate(&self.markdown, pages)?;
        let page_corrections = PageCorrections(self.page_corrections);
        page_corrections.validate(pages)?;
        let mut seen = HashSet::new();
        for crop in &self.crops {
            ensure!(
                crop.page() <= pages && self.markdown.contains(&crop.src) && seen.insert(&crop.src),
                "Invalid OCR image reference"
            );
        }
        let batch = if let Some(mut file) = self.spool {
            let batch = Batch::reserve(c, dir, self.sizes.keys().cloned().collect())?;
            file.rewind()?;
            // The file follows first occurrence order, unrelated to hash order.
            let mut sizes = self.sizes;
            for crop in &self.crops {
                let hash = crop.sha256.as_ref().context("Missing image hash")?;
                if let Some(n) = sizes.remove(hash) {
                    let mut png = vec![0; n];
                    file.read_exact(&mut png)?;
                    batch.put(c, hash, &png)?;
                }
            }
            Some(batch)
        } else {
            None
        };
        Ok(Checkpoint {
            result: Ocr {
                markdown: self.markdown,
                page_ranges,
                page_corrections,
                title: None,
                metadata_ms: None,
                images: Default::default(),
            },
            crops: self.crops,
            batch,
        })
    }
}
