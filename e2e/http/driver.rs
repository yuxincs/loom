//! Translate shared actions into public HTTP requests and observed results.
use super::{collections, documents};
use crate::{
    corpus::{self, Document},
    harness::{Backend, Library},
    plan::{Input, CREATED},
};
use anyhow::{ensure, Context, Result};
use pulldown_cmark::{Event, Parser, Tag, TagEnd};
use serde_json::{json, Value};
use std::{fs, time::Duration};

#[derive(Default)]
pub struct Session {
    selected: Option<i64>,
    created: Option<i64>,
    page: Option<usize>,
}

impl Session {
    fn id(&self) -> Result<i64> {
        self.selected.context("no open document")
    }

    async fn detail(&self, app: &Backend) -> Result<Value> {
        let id = self.id()?;
        let doc = app.json(&format!("/documents/{id}")).await?;
        ensure!(
            doc["id"] == id,
            "wrong document returned by detail endpoint"
        );
        Ok(doc)
    }

    fn document_count(&self, lib: &Library) -> usize {
        lib.ids.len() + usize::from(self.created.is_some())
    }

    async fn open_new(
        &mut self,
        lib: &Library,
        response: &Value,
        temporary: bool,
    ) -> Result<Value> {
        let id = response["id"].as_i64().context("missing new ID")?;
        ensure!(!lib.ids.values().any(|&seed| seed == id) && self.created != Some(id));
        // The runner records a new corpus ID only after inspecting this result.
        let expected = self.document_count(lib) + 1;
        if temporary {
            ensure!(
                self.created.is_none(),
                "a temporary document is already open"
            );
            self.created = Some(id);
        }
        self.selected = Some(id);
        self.page = None;
        lib.backend.wait(expected, 30).await?;
        self.detail(&lib.backend).await
    }

    async fn upload(&mut self, lib: &Library, file: &str, title: &str) -> Result<Value> {
        let alias = corpus::alias(file);
        ensure!(
            alias.is_some() || file == corpus::SCAN,
            "unknown upload file"
        );
        let upload = Document {
            name: file.to_owned(),
            title: title.to_owned(),
            bytes: fs::read(lib.root.join("uploads").join(file))?,
            record: Value::Null,
        };
        let previous = if let Some(name) = alias {
            ensure!(upload.bytes == lib.doc(name).bytes, "staged upload changed");
            lib.ids.get(name).copied()
        } else {
            self.created
        };
        let app = &lib.backend;
        let reply = app.upload_request(&upload).send().await?;
        let status = reply.status().as_u16();
        ensure!(matches!(status, 200 | 201), "upload returned HTTP {status}");
        let response: Value = reply.json().await?;
        let saved = if status == 201 {
            ensure!(previous.is_none(), "server created another copy of {file}");
            self.open_new(lib, &response, alias.is_none()).await?
        } else {
            let id = response["id"].as_i64().context("upload ID")?;
            ensure!(
                previous == Some(id),
                "unexpected reused upload ID for {file}"
            );
            self.selected = Some(id);
            self.page = None;
            app.wait(self.document_count(lib), 30).await?;
            let doc = self.detail(app).await?;
            ensure!(response["title"] == doc["title"]);
            doc
        };
        let mut observed = opened(&saved);
        observed["duplicate"] = response
            .get("upload_duplicate")
            .cloned()
            .unwrap_or(json!(false));
        Ok(observed)
    }

    pub async fn perform(&mut self, lib: &mut Library, input: &Input) -> Result<Value> {
        let app = &mut lib.backend;
        match input {
            Input::Start { .. } => {
                *self = Self::default();
                count(app).await
            }
            Input::Search { query } => {
                let results = app.search(json!({"q": query, "semantic": true})).await?;
                let first = &results["documents"][0];
                Ok(json!({"document":first["id"], "text":first["snippet"]}))
            }
            Input::Open { document } => {
                let id = if document == CREATED {
                    self.created
                } else {
                    lib.ids.get(document).copied()
                }
                .context("unknown document")?;
                self.selected = Some(id);
                self.page = None;
                let doc = self.detail(app).await?;
                let original = app
                    .get(&format!("/documents/{id}/file?variant=original"))
                    .send()
                    .await?
                    .error_for_status()?
                    .bytes()
                    .await?;
                ensure!(!original.is_empty(), "empty original file");
                if document != CREATED {
                    ensure!(original == lib.doc(document).bytes);
                }
                Ok(opened(&doc))
            }
            Input::Read {} => {
                let doc = self.detail(app).await?;
                let text = match self.page {
                    Some(page) => documents::page_text(&doc, page)?,
                    None => doc["content"].as_str().context("OCR text")?.to_owned(),
                };
                let images = loaded_images(app, &doc, self.page, &text).await?;
                Ok(json!({"text":text, "images":images}))
            }
            Input::Collect { name } | Input::CreateCollection { name, .. } => {
                let description = match input {
                    Input::CreateCollection { description, .. } => description.as_str(),
                    _ => "",
                };
                let id = collections::save(app, None, name, description).await?;
                if matches!(input, Input::Collect { .. }) {
                    collections::set_member(app, id, self.id()?, true).await?;
                }
                let row = collection(app, name).await?;
                ensure!(row["id"] == id);
                Ok(json!({"collection":row["name"]}))
            }
            Input::Relaunch {} => {
                self.selected = None;
                self.page = None;
                app.http = reqwest::Client::builder()
                    .no_proxy()
                    .timeout(Duration::from_secs(20))
                    .build()?;
                count(app).await
            }
            Input::CheckCollection { name } => {
                let row = collection(app, name).await?;
                let id = row["id"].as_i64().context("collection ID")?;
                let list = app
                    .json(&format!("/documents?collection={id}&limit=100"))
                    .await?;
                ensure!(
                    row["count"] == list["total"],
                    "inconsistent collection count"
                );
                documents(&list)
            }
            Input::DeleteCollection { name } => {
                let row = collection(app, name).await?;
                let id = row["id"].as_i64().context("collection ID")?;
                let response = app
                    .http
                    .delete(format!("{}/collections/{id}", app.url))
                    .send()
                    .await?;
                ensure!(response.status() == 204);
                count(app).await
            }
            Input::Page { number } => {
                ensure!(*number > 0, "pages are one-based");
                let id = self.id()?;
                let url = format!("/documents/{id}/thumbnail?page={number}&width=192");
                let bytes = app
                    .get(&url)
                    .send()
                    .await?
                    .error_for_status()?
                    .bytes()
                    .await?;
                image::load_from_memory(&bytes)?;
                let doc = self.detail(app).await?;
                let page = doc["page_ranges"][number - 1]["page"]
                    .as_u64()
                    .context("missing page number")?;
                self.page = Some(*number);
                Ok(json!({"page":page}))
            }
            Input::Reprocess {} => {
                let id = self.id()?;
                let doc = self.detail(app).await?;
                let revision = doc["revision"].as_str().context("revision")?;
                let request = app
                    .http
                    .post(format!("{}/documents/{id}/reprocess", app.url))
                    .query(&[("revision", revision)]);
                documents::request(request, 202).await?;
                let ready = documents::wait_for_reprocess(app, id).await?;
                ensure!(ready["status"] == "ready" && ready["reprocess_failed"] != true);
                Ok(opened(&ready))
            }
            Input::Upload { file, title } => self.upload(lib, file, title).await,
            Input::InspectScan {} => {
                let doc = self.detail(app).await?;
                let original =
                    documents::revision_bytes(app, &doc, "file?variant=original").await?;
                let modified =
                    documents::revision_bytes(app, &doc, "file?variant=modified").await?;
                ensure!(
                    original == fs::read(lib.root.join("uploads").join(corpus::SCAN))?,
                    "original scan changed"
                );
                Ok(json!({
                    "orientation": image_orientation(&modified)?,
                    "originalOrientation": image_orientation(&original)?,
                }))
            }
            Input::CheckDuplicate {} => {
                let doc = self.detail(app).await?;
                let matched = &doc["duplicate_matches"][0];
                ensure!(matched["kind"] == "text", "no matching OCR duplicate");
                Ok(json!({"document":matched["id"]}))
            }
            Input::Duplicates {} => {
                let list = app.json("/documents?duplicates=true&limit=100").await?;
                ensure!(
                    list["duplicate_total"] == list["total"],
                    "inconsistent duplicate count"
                );
                documents(&list)
            }
            Input::DeleteCreated {} => {
                let id = self.created.context("nothing created")?;
                ensure!(self.id()? == id);
                app.delete(id).await?;
                ensure!(app.get(&format!("/documents/{id}")).send().await?.status() == 404);
                *self = Self::default();
                count(app).await
            }
            Input::Merge { documents } => {
                let mut sources = Vec::new();
                for name in documents {
                    let id = lib.ids.get(name).context("unknown source document")?;
                    let doc = app.json(&format!("/documents/{id}")).await?;
                    sources.push(json!({"id":id, "revision":doc["revision"]}));
                }
                let request = app
                    .http
                    .post(format!("{}/documents/merge", app.url))
                    .header("Idempotency-Key", uuid::Uuid::new_v4().to_string())
                    .json(&json!({"sources":sources,"delete_sources":false}));
                let doc = documents::request(request, 201).await?;
                Ok(opened(&self.open_new(lib, &doc, true).await?))
            }
            Input::EditPages { order } => {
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
                let doc = documents::request(request, 200).await?;
                ensure!(doc["id"] == id && doc["revision"] != before["revision"]);
                app.wait(lib.ids.len() + 1, 30).await?;
                let saved = self.detail(app).await?;
                ensure!(saved["pages"] == order.len());
                self.page = None;
                Ok(opened(&saved))
            }
        }
    }
}

fn image_orientation(bytes: &[u8]) -> Result<&'static str> {
    let image = image::load_from_memory(bytes)?;
    Ok(match image.width().cmp(&image.height()) {
        std::cmp::Ordering::Less => "portrait",
        std::cmp::Ordering::Greater => "landscape",
        std::cmp::Ordering::Equal => "square",
    })
}

fn opened(doc: &Value) -> Value {
    json!({"document":doc["id"], "title":doc["title"]})
}

async fn count(app: &Backend) -> Result<Value> {
    let list = app.json("/documents?limit=1").await?;
    Ok(json!({"count":list["total"]}))
}

fn documents(list: &Value) -> Result<Value> {
    let ids = list["documents"]
        .as_array()
        .context("missing document list")?
        .iter()
        .map(|doc| doc["id"].as_i64().context("document ID"))
        .collect::<Result<Vec<_>>>()?;
    ensure!(list["total"] == ids.len(), "incomplete document list");
    Ok(json!({"documents":ids, "count":list["total"]}))
}

async fn collection(app: &Backend, name: &str) -> Result<Value> {
    collections::settled(app)
        .await?
        .as_array()
        .context("collections")?
        .iter()
        .find(|row| row["name"] == name.trim())
        .cloned()
        .context("missing collection")
}

// Match references in reading order. Separate OCR sections can reuse a crop
// name, so each occurrence consumes one entry from the current page's manifest.
async fn loaded_images(
    app: &Backend,
    doc: &Value,
    page: Option<usize>,
    text: &str,
) -> Result<Vec<String>> {
    let mut images = doc["images"]
        .as_array()
        .context("image manifest")?
        .iter()
        .filter(|img| page.is_none_or(|n| img["page"] == n))
        .collect::<Vec<_>>();
    let mut labels = Vec::new();
    let mut events = Parser::new(text);
    while let Some(event) = events.next() {
        let Event::Start(Tag::Image { dest_url, .. }) = event else {
            continue;
        };
        let Some(index) = images
            .iter()
            .position(|img| img["src"] == dest_url.as_ref())
        else {
            continue;
        };
        let id = images.remove(index)["id"].as_i64().context("image ID")?;
        let url = format!("/documents/{}/images/{id}", doc["id"]);
        let bytes = app
            .get(&url)
            .send()
            .await?
            .error_for_status()?
            .bytes()
            .await?;
        image::load_from_memory_with_format(&bytes, image::ImageFormat::Png)?;
        let mut label = String::new();
        for part in events.by_ref() {
            match part {
                Event::End(TagEnd::Image) => break,
                Event::Text(s) | Event::Code(s) => label.push_str(&s),
                _ => {}
            }
        }
        labels.push(label);
    }
    Ok(labels)
}
