//! Outbound provider client. The private wire contract lives in api/ai.json.
//! No inference endpoints are mounted on Loom's HTTP listeners.
mod config;
mod http;
mod rerank;
pub mod settings;
mod vector;

use crate::{embeddings::Model, metadata};
use anyhow::{ensure, Context, Result};
use base64::{engine::general_purpose::STANDARD, Engine};
use config::{Config, Endpoint};
use http::response;
pub(crate) use http::{send, ProviderError};
use reqwest::{header::AUTHORIZATION, redirect::Policy, Method, RequestBuilder};
use serde::Deserialize;
use serde_json::{json, Value};
use std::{
    num::NonZeroU16,
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc,
    },
    time::Duration,
};

#[derive(Clone)]
pub(crate) struct Client {
    http: reqwest::Client,
    config: Arc<Config>,
    small_rerank_batches: Arc<AtomicBool>,
}

#[derive(Deserialize)]
pub(crate) struct Embedding {
    pub model_id: String,
    pub embedding: Vec<f32>,
}

#[derive(Deserialize)]
struct Message {
    content: String,
}

#[derive(Deserialize)]
struct Choice {
    finish_reason: String,
    message: Message,
}

#[derive(Deserialize)]
struct Completion {
    choices: [Choice; 1],
}

#[derive(Deserialize)]
struct Title {
    title: String,
}

impl Client {
    pub fn from_env() -> Result<Self> {
        Ok(Self {
            http: reqwest::Client::builder()
                .no_proxy()
                .redirect(Policy::none())
                .connect_timeout(Duration::from_secs(6))
                .timeout(Duration::from_secs(1900))
                .build()?,
            config: Arc::new(Config::load()?),
            small_rerank_batches: Arc::new(AtomicBool::new(false)),
        })
    }

    pub fn legacy_refresh(&self, port: NonZeroU16) -> Result<Self> {
        let mut copy = self.clone();
        Arc::make_mut(&mut copy.config).legacy_refresh(port)?;
        Ok(copy)
    }

    pub fn ocr_model(&self) -> Option<&str> {
        (!self.config.ocr.legacy).then_some(&self.config.ocr.model)
    }

    fn request(&self, endpoint: &Endpoint, method: Method, path: &str) -> Result<RequestBuilder> {
        let mut request = self.http.request(method, endpoint.base.join(path)?);
        if let Some(token) = &endpoint.token {
            request = request.header(AUTHORIZATION, token.clone());
        }
        Ok(request)
    }

    pub fn legacy_ocr(&self) -> Result<Option<RequestBuilder>> {
        let endpoint = &self.config.ocr;
        endpoint
            .legacy
            .then(|| self.request(endpoint, Method::POST, "ocr"))
            .transpose()
    }

    #[cfg(feature = "test-fixtures")]
    pub async fn pause(&self) -> Result<()> {
        let worker = (
            std::process::id(),
            format!("{:?}", std::thread::current().id()),
        );
        response(
            self.http
                .post(self.config.fixture_base.join("/pause-ocr")?)
                .timeout(Duration::from_secs(30))
                .json(&worker),
        )
        .await
    }

    pub fn concurrency(&self) -> usize {
        self.config.concurrency
    }

    async fn chat(
        &self,
        endpoint: &Endpoint,
        body: Value,
        timeout: Duration,
    ) -> Result<(String, bool)> {
        let request = self
            .request(endpoint, Method::POST, "chat/completions")?
            .timeout(timeout)
            .json(&body);
        drop(body);
        let Completion { choices: [choice] } = response(request).await?;
        let partial = match choice.finish_reason.as_str() {
            "stop" => false,
            "length" => true,
            _ => anyhow::bail!("Provider did not complete the requested text"),
        };
        Ok((choice.message.content, partial))
    }

    pub async fn ocr(
        &self,
        png: Vec<u8>,
        prompt: &'static str,
        max_tokens: u32,
        loop_guard: bool,
    ) -> Result<(String, bool)> {
        let endpoint = &self.config.ocr;
        let mut url = String::from("data:image/png;base64,");
        STANDARD.encode_string(png, &mut url);
        let mut body = json!({
            "model": endpoint.model, "stream": false, "temperature": 0, "max_tokens": max_tokens,
            "messages": [{"role":"user", "content":[
                {"type":"image_url","image_url":{"url":url}},
                {"type":"text","text":prompt}
            ]}]
        });
        if loop_guard {
            body["frequency_penalty"] = json!(0.8);
        }
        self.chat(endpoint, body, Duration::from_secs(300)).await
    }

    pub fn local_metadata(&self) -> bool {
        !self.config.metadata.legacy && self.config.metadata.model.is_empty()
    }

    pub fn legacy_metadata(&self) -> bool {
        self.config.metadata.legacy
    }

    pub async fn title(&self, markdown: &str) -> Result<String> {
        let endpoint = &self.config.metadata;
        let text = markdown.trim();
        if text.is_empty() {
            return Ok("Untitled".to_owned());
        }
        let timeout = Duration::from_secs(20);
        let metadata: Title = if endpoint.legacy {
            // Stay below the old 8 MiB JSON limit even for escaped control bytes.
            let mut excerpt = &text[..text.floor_char_boundary(8 * 1024 * 1024)];
            while serde_json::to_vec(&json!({"content":excerpt}))?.len() > 8 * 1024 * 1024 {
                excerpt = &excerpt[..excerpt.floor_char_boundary(excerpt.len() / 2)];
            }
            response(
                self.request(endpoint, Method::POST, "title")?
                    .timeout(timeout)
                    .json(&json!({"content":excerpt})),
            )
            .await?
        } else if endpoint.model.is_empty() {
            return tokio::task::block_in_place(|| metadata::extract(text))
                .context("No readable title");
        } else {
            let excerpt = tokio::task::block_in_place(|| metadata::excerpt(text));
            let body = metadata::title_request(&endpoint.model, &excerpt);
            let (content, partial) = self.chat(endpoint, body, timeout).await?;
            ensure!(!partial, "Truncated title response");
            serde_json::from_str(&content).map_err(|_| anyhow::anyhow!("Invalid title response"))?
        };
        let title = metadata.title.trim();
        ensure!(
            !title.is_empty()
                && title.chars().count() <= 240
                && !title.chars().any(char::is_control),
            "Invalid generated title"
        );
        Ok(title.to_owned())
    }

    pub fn legacy_embedding(&self) -> bool {
        self.config.embedding.legacy
    }

    fn configured_model(&self) -> Option<Model> {
        (!self.legacy_embedding()).then(|| Model {
            model_id: self.config.space.model_id.clone(),
            dimensions: self.config.space.dimensions,
        })
    }

    pub async fn legacy_model(&self) -> Result<Model> {
        ensure!(
            self.legacy_embedding(),
            "Expected a legacy embedding provider"
        );
        response(
            self.request(&self.config.embedding, Method::GET, "embeddings/model")?
                .timeout(Duration::from_secs(6)),
        )
        .await
    }

    pub async fn embed(&self, text: &str, query: bool) -> Result<Embedding> {
        #[derive(Deserialize)]
        struct Response {
            model: Option<String>,
            data: [vector::Vector; 1],
        }
        ensure!(
            !text.trim().is_empty() && text.chars().count() <= 1500,
            "Invalid embedding input"
        );
        let endpoint = &self.config.embedding;
        let request = self.request(endpoint, Method::POST, "embeddings")?;
        // Interactive searches enforce an absolute deadline around the whole
        // embedding operation. Only background indexing has its own timer.
        let request = if query {
            request
        } else {
            request.timeout(Duration::from_secs(120))
        };
        let mut result: Embedding =
            if endpoint.legacy {
                response(request.json(&json!({"content":text, "query":query}))).await?
            } else {
                let prefix = if query {
                    &self.config.space.query_prefix
                } else {
                    &self.config.space.passage_prefix
                };
                let Response { model, data: [item] } = response(request.json(&json!({
                "model":endpoint.model,"input":format!("{prefix}{text}"),"encoding_format":"float"
            })))
            .await?;
                ensure!(
                    model.as_ref().is_none_or(|name| name == &endpoint.model),
                    "Embedding provider returned a different model"
                );
                ensure!(
                    item.index == 0 && item.embedding.len() == self.config.space.dimensions,
                    "Unexpected embedding dimension or index"
                );
                Embedding {
                    model_id: self.config.space.model_id.clone(),
                    embedding: item.embedding,
                }
            };
        ensure!(!result.model_id.trim().is_empty(), "Invalid embedding");
        result.embedding = vector::normalized(result.embedding).context("Invalid embedding")?;
        Ok(result)
    }

    pub fn rerank_enabled(&self) -> bool {
        !self.config.rerank.model.is_empty()
    }

    pub fn same_reranker(&self, other: &Self) -> bool {
        self.config.rerank.model == other.config.rerank.model
            && self.config.logits == other.config.logits
    }

    pub async fn rerank(
        &self,
        query: &str,
        documents: &[String],
        deadline: tokio::time::Instant,
    ) -> Result<Vec<f64>> {
        ensure!(self.rerank_enabled(), "Reranking is disabled");
        // All compatibility calls share the original deadline. Never expose
        // partial scores to search or commit a partial collection decision.
        let scores = tokio::time::timeout_at(deadline, self.rerank_all(query, documents)).await??;
        // Decoding and validating the last batch can finish after the timer
        // expires without yielding to the runtime.
        ensure!(tokio::time::Instant::now() < deadline, "Reranking expired");
        Ok(scores)
    }

    async fn rerank_all(&self, query: &str, documents: &[String]) -> Result<Vec<f64>> {
        const SMALL: usize = 10;
        if documents.len() <= SMALL {
            return self.rerank_batch(query, documents).await;
        }
        if !self.config.rerank.legacy && !self.small_rerank_batches.load(Ordering::Relaxed) {
            match self.rerank_batch(query, documents).await {
                // Older providers can reject the larger array during validation.
                // Do not retry outages, auth errors or malformed scores.
                Err(err)
                    if matches!(
                        err.downcast_ref::<ProviderError>(),
                        Some(ProviderError::Status(400 | 413 | 422))
                    ) => {}
                result => return result,
            }
        }
        let mut scores = Vec::with_capacity(documents.len());
        for batch in documents.chunks(SMALL) {
            scores.extend(self.rerank_batch(query, batch).await?);
        }
        // Remember the smaller limit only after a complete successful retry.
        self.small_rerank_batches.store(true, Ordering::Relaxed);
        Ok(scores)
    }

    async fn rerank_batch(&self, query: &str, documents: &[String]) -> Result<Vec<f64>> {
        let endpoint = &self.config.rerank;
        let mut body = json!({"query":query, "documents":documents});
        if !endpoint.legacy {
            body["model"] = json!(endpoint.model);
        }
        let ranking: rerank::Ranking =
            response(self.request(endpoint, Method::POST, "rerank")?.json(&body)).await?;
        ranking.scores(documents.len(), endpoint.legacy, self.config.logits)
    }
}
