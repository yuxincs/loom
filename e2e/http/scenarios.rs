//! Interpret the same user actions as the browser and the Swift UI driver.
use super::{collections, editing, reprocess};
use crate::{
    harness::{Backend, Library},
    plan::{Plan, Step},
};
use anyhow::{ensure, Context, Result};
use serde_json::{json, Value};
use std::time::Duration;

pub async fn run(lib: &mut Library, plan: &Plan) -> Result<()> {
    for scenario in &plan.scenarios {
        let mut session = Session::default();
        for (i, step) in scenario.steps.iter().enumerate() {
            session
                .perform(lib, plan, step)
                .await
                .with_context(|| format!("[http] {} step {}: {step:?}", scenario.name, i + 1))?;
        }
        ensure!(
            session.created.is_none(),
            "{} left a temporary document",
            scenario.name
        );
        println!("[http] passed {}", scenario.name);
    }
    Ok(())
}

#[derive(Default)]
struct Session {
    selected: Option<i64>,
    created: Option<i64>,
    page: Option<usize>,
}

impl Session {
    fn id(&self) -> Result<i64> {
        self.selected.context("no open document")
    }

    async fn detail(&self, app: &Backend) -> Result<Value> {
        app.json(&format!("/documents/{}", self.id()?)).await
    }

    async fn created(&mut self, lib: &Library, response: &Value, title: &str) -> Result<()> {
        let id = response["id"].as_i64().context("missing new ID")?;
        ensure!(!lib.ids.values().any(|&seed| seed == id) && self.created.is_none());
        self.created = Some(id);
        self.selected = Some(id);
        lib.backend.wait(lib.docs.len() + 1, 30).await?;
        let detail = self.detail(&lib.backend).await?;
        ensure!(
            detail["title"] == title,
            "expected {title}, got {}",
            detail["title"]
        );
        Ok(())
    }

    async fn perform(&mut self, lib: &mut Library, plan: &Plan, step: &Step) -> Result<()> {
        let app = &mut lib.backend;
        match step {
            Step::Search {
                query,
                document,
                snippet,
            } => {
                let results = app.search(json!({"q": query, "semantic": true})).await?;
                let first = &results["documents"][0];
                ensure!(first["id"] == plan.documents[document]);
                ensure!(first["snippet"]
                    .as_str()
                    .context("preview")?
                    .contains(snippet));
            }
            Step::Open { document } => {
                let id = plan.documents[document];
                self.selected = Some(id);
                self.page = None;
                ensure!(self.detail(app).await?["id"] == id);
                let original = app
                    .get(&format!("/documents/{id}/file?variant=original"))
                    .send()
                    .await?
                    .error_for_status()?
                    .bytes()
                    .await?;
                ensure!(original == lib.doc(document).bytes);
            }
            Step::Read { text, image } => {
                let doc = self.detail(app).await?;
                let body = match self.page {
                    Some(page) => editing::text(&doc, page)?,
                    None => doc["content"].as_str().context("OCR text")?.to_owned(),
                };
                ensure!(body.contains(text), "missing text {text}");
                if let Some(label) = image {
                    ensure!(body.contains(&format!("![{label}](")));
                    let image_id = doc["images"][0]["id"].as_i64().context("figure")?;
                    let url = format!("/documents/{}/images/{image_id}", self.id()?);
                    let bytes = app
                        .get(&url)
                        .send()
                        .await?
                        .error_for_status()?
                        .bytes()
                        .await?;
                    image::load_from_memory_with_format(&bytes, image::ImageFormat::Png)?;
                }
            }
            Step::Collect { name } => {
                let id = collections::save(app, None, name, "").await?;
                collections::set_member(app, id, self.id()?, true).await?;
            }
            Step::Relaunch => {
                *self = Self::default();
                app.http = reqwest::Client::builder()
                    .no_proxy()
                    .timeout(Duration::from_secs(20))
                    .build()?;
            }
            Step::CheckCollection { name, document } => {
                let id = collection_id(app, name).await?;
                collections::members(app, id, &[plan.documents[document]]).await?;
            }
            Step::DeleteCollection { name } => {
                let id = collection_id(app, name).await?;
                let response = app
                    .http
                    .delete(format!("{}/collections/{id}", app.url))
                    .send()
                    .await?;
                ensure!(response.status() == 204);
            }
            Step::Page { number } => {
                let url = format!(
                    "/documents/{}/thumbnail?page={number}&width=192",
                    self.id()?
                );
                let bytes = app
                    .get(&url)
                    .send()
                    .await?
                    .error_for_status()?
                    .bytes()
                    .await?;
                image::load_from_memory(&bytes)?;
                self.page = Some(*number);
            }
            Step::Reprocess => {
                let id = self.id()?;
                let doc = self.detail(app).await?;
                let revision = doc["revision"].as_str().context("revision")?;
                let request = app
                    .http
                    .post(format!("{}/documents/{id}/reprocess", app.url))
                    .query(&[("revision", revision)]);
                editing::request(request, 202).await?;
                let ready = reprocess::settled(app, id).await?;
                ensure!(ready["status"] == "ready" && ready["reprocess_failed"] != true);
            }
            Step::Upload { title } => {
                let mut scan = plan.scan.clone();
                scan.title.clone_from(title);
                let doc = app.upload_detail(&scan).await?;
                self.created(lib, &doc, title).await?;
            }
            Step::CheckDuplicate { document } => {
                let doc = self.detail(app).await?;
                let matched = &doc["duplicate_matches"][0];
                ensure!(
                    doc["duplicate_count"] == 1
                        && matched["id"] == plan.documents[document]
                        && matched["kind"] == "text"
                );
            }
            Step::RepeatUpload { title } => {
                let before = self.detail(app).await?;
                let mut scan = plan.scan.clone();
                scan.title.clone_from(title);
                let doc = editing::request(app.upload_request(&scan), 200).await?;
                ensure!(doc["upload_duplicate"] == true && doc["id"] == self.id()?);
                ensure!(
                    doc["title"] == before["title"]
                        && self.detail(app).await?["title"] == before["title"]
                );
            }
            Step::DeleteCreated => {
                let id = self.created.context("nothing created")?;
                ensure!(self.id()? == id);
                app.delete(id).await?;
                ensure!(app.get(&format!("/documents/{id}")).send().await?.status() == 404);
                *self = Self::default();
            }
            Step::Merge { documents, title } => {
                let mut sources = Vec::new();
                for name in documents {
                    let id = plan.documents[name];
                    let doc = app.json(&format!("/documents/{id}")).await?;
                    sources.push(json!({"id":id, "revision":doc["revision"]}));
                }
                let request = app
                    .http
                    .post(format!("{}/documents/merge", app.url))
                    .header("Idempotency-Key", uuid::Uuid::new_v4().to_string())
                    .json(&json!({"sources":sources,"delete_sources":false}));
                let doc = editing::request(request, 201).await?;
                self.created(lib, &doc, title).await?;
            }
            Step::EditPages { order, title } => {
                let id = self.id()?;
                ensure!(
                    Some(id) == self.created,
                    "refusing to edit a corpus document"
                );
                let before = self.detail(app).await?;
                let request = app
                    .http
                    .put(format!("{}/documents/{id}/pages", app.url))
                    .json(&json!({"revision":before["revision"], "pages":order}));
                let doc = editing::request(request, 200).await?;
                ensure!(doc["id"] == id && doc["revision"] != before["revision"]);
                app.wait(lib.docs.len() + 1, 30).await?;
                let saved = self.detail(app).await?;
                ensure!(saved["pages"] == order.len() && saved["title"] == *title);
            }
        }
        Ok(())
    }
}

async fn collection_id(app: &Backend, name: &str) -> Result<i64> {
    collections::settled(app)
        .await?
        .as_array()
        .context("collections")?
        .iter()
        .find(|row| row["name"] == name)
        .and_then(|row| row["id"].as_i64())
        .context("missing collection")
}
