//! Provider origins and credentials belong to the deployment. Only model
//! choices and their input/score conventions can be stored in a library.
use anyhow::{ensure, Context, Result};
use reqwest::{header::HeaderValue, Url};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use std::{env, num::NonZeroU16};

const DEFAULT_EMBEDDING: &str = "qwen3-embedding-0.6b";

#[derive(Clone)]
pub(super) struct Endpoint {
    pub base: Url,
    pub token: Option<HeaderValue>,
    pub model: String,
    pub legacy: bool,
}

fn get(name: &str) -> Result<Option<String>> {
    match env::var(name) {
        Ok(value) => Ok(Some(value)),
        Err(env::VarError::NotPresent) => Ok(None),
        Err(_) => anyhow::bail!("Invalid UTF-8 in {name}"),
    }
}

fn base_url(value: &str, name: &str) -> Result<Url> {
    let url = Url::parse(&format!("{}/", value.trim_end_matches('/')))
        .with_context(|| format!("Invalid {name}"))?;
    ensure!(
        matches!(url.scheme(), "http" | "https")
            && url.has_host()
            && url.username().is_empty()
            && url.password().is_none()
            && url.query().is_none()
            && url.fragment().is_none(),
        "{name} must be an HTTP(S) base URL without credentials, query or fragment"
    );
    #[cfg(feature = "test-fixtures")]
    ensure!(
        url.scheme() == "http" && url.host_str() == Some("127.0.0.1"),
        "Fixtures require an isolated loopback model endpoint"
    );
    Ok(url)
}

fn bearer(key: Option<String>) -> Result<Option<HeaderValue>> {
    let Some(key) = key.filter(|s| !s.is_empty()) else {
        return Ok(None);
    };
    ensure!(
        !key.chars().any(char::is_whitespace),
        "Invalid provider API key"
    );
    let mut header = HeaderValue::from_str(&format!("Bearer {key}"))?;
    header.set_sensitive(true);
    Ok(Some(header))
}

fn name(value: String) -> Result<String> {
    ensure!(
        !value.trim().is_empty() && value.len() <= 512 && !value.chars().any(char::is_control),
        "Invalid model identifier"
    );
    Ok(value)
}

#[derive(Default, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Overrides {
    #[serde(skip_serializing_if = "Option::is_none")]
    ocr: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    metadata: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    embedding: Option<Embedding>,
    #[serde(skip_serializing_if = "Option::is_none")]
    rerank: Option<Rerank>,
}

impl Overrides {
    pub fn parse(value: Value) -> Result<Self> {
        // Serde also accepts positional arrays for structs and null for
        // Option. Neither should silently clear saved model choices.
        fn valid(v: &Value) -> bool {
            match v {
                Value::Object(fields) => fields.values().all(valid),
                Value::Array(_) | Value::Null => false,
                _ => true,
            }
        }
        ensure!(
            valid(&value),
            "Expected named settings with non-null values"
        );
        Ok(serde_json::from_value(value)?)
    }
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Embedding {
    model: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    dimensions: Option<usize>,
    #[serde(skip_serializing_if = "Option::is_none")]
    identity: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    query_prefix: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    passage_prefix: Option<String>,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Rerank {
    model: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    score: Option<Score>,
}

#[derive(Clone, Copy, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
enum Score {
    Logit,
    Probability,
}

#[derive(Clone)]
pub(super) struct Space {
    pub dimensions: usize,
    identity: String,
    pub model_id: String,
    pub query_prefix: String,
    pub passage_prefix: String,
}

impl Embedding {
    fn resolve(&self, defaults: Option<&Space>) -> Result<Space> {
        let alias = self.model.to_ascii_lowercase();
        let qwen3 = alias.contains("qwen3-embedding");
        // Preserve the historical width for existing 4B and custom aliases.
        let dimensions = self
            .dimensions
            .or_else(|| defaults.map(|d| d.dimensions))
            .unwrap_or(match alias.as_str() {
                DEFAULT_EMBEDDING | "qwen3-embedding:0.6b" => 1024,
                _ => 2560,
            });
        ensure!(
            (1..=65536).contains(&dimensions),
            "Expected 1 to 65536 embedding dimensions"
        );
        let query_prefix = self
            .query_prefix
            .as_deref()
            .or_else(|| defaults.map(|d| d.query_prefix.as_str()))
            .unwrap_or(if qwen3 {
                super::vector::QUERY_PREFIX
            } else {
                ""
            })
            .to_owned();
        let passage_prefix = self
            .passage_prefix
            .as_deref()
            .or_else(|| defaults.map(|d| d.passage_prefix.as_str()))
            .unwrap_or_default()
            .to_owned();
        let identity = match self
            .identity
            .as_ref()
            .or_else(|| defaults.map(|d| &d.identity))
        {
            Some(id) => name(id.clone())?,
            None => {
                let scheme = if qwen3 { "last-l2-v1" } else { "l2-v1" };
                format!("{}/{scheme}", self.model)
            }
        };
        let mut model_id = identity.clone();
        if !passage_prefix.is_empty() {
            use sha2::{Digest, Sha256};
            model_id.push_str(&format!(
                "/prefix-{:x}",
                Sha256::digest(passage_prefix.as_bytes())
            ));
        }
        Ok(Space {
            dimensions,
            identity,
            model_id,
            query_prefix,
            passage_prefix,
        })
    }
}

#[derive(Clone)]
pub(super) struct Config {
    pub ocr: Endpoint,
    pub metadata: Endpoint,
    pub embedding: Endpoint,
    pub rerank: Endpoint,
    pub space: Space,
    pub concurrency: usize,
    pub logits: bool,
    #[cfg(feature = "test-fixtures")]
    pub fixture_base: Url,
}

impl Config {
    pub fn load() -> Result<Self> {
        let common = get("LOOM_INFERENCE_URL")?;
        let legacy = common
            .is_none()
            .then(|| get("LOOM_AI_URL"))
            .transpose()?
            .flatten();
        let base = if let Some(url) = &legacy {
            base_url(url, "LOOM_AI_URL")?.join("v1/")?
        } else {
            base_url(
                common.as_deref().unwrap_or("http://127.0.0.1:8080/v1"),
                "LOOM_INFERENCE_URL",
            )?
        };
        let shared = bearer(get("LOOM_INFERENCE_API_KEY")?)?;
        let role = |role: &str, default_model: &str| -> Result<Endpoint> {
            let key = format!("LOOM_{role}_URL");
            let custom = get(&key)?;
            let token = match get(&format!("LOOM_{role}_API_KEY"))? {
                Some(key) => bearer(Some(key))?,
                None if custom.is_none() => shared.clone(),
                None => None,
            };
            let model =
                get(&format!("LOOM_{role}_MODEL"))?.unwrap_or_else(|| default_model.to_owned());
            let model = if model.is_empty() && matches!(role, "METADATA" | "RERANK") {
                model
            } else {
                name(model)?
            };
            Ok(Endpoint {
                model,
                base: match custom.as_deref() {
                    Some(raw) => base_url(raw, &key)?,
                    None => base.clone(),
                },
                token,
                legacy: legacy.is_some() && custom.is_none(),
            })
        };
        let embedding = role("EMBEDDING", DEFAULT_EMBEDDING)?;
        let space = Embedding {
            model: embedding.model.clone(),
            dimensions: get("LOOM_EMBEDDING_DIMENSIONS")?
                .map(|s| s.parse())
                .transpose()?,
            identity: get("LOOM_EMBEDDING_ID")?,
            query_prefix: get("LOOM_EMBEDDING_QUERY_PREFIX")?,
            passage_prefix: get("LOOM_EMBEDDING_PASSAGE_PREFIX")?,
        }
        .resolve(None)?;
        let concurrency = get("LOOM_OCR_CONCURRENCY")?.map_or(Ok(1), |s| s.parse::<usize>())?;
        ensure!(
            (1..=64).contains(&concurrency),
            "Invalid LOOM_OCR_CONCURRENCY"
        );
        let rerank = role("RERANK", "bge-reranker-v2-m3")?;
        let logits = match get("LOOM_RERANK_SCORE")?.as_deref() {
            None => rerank.legacy,
            Some("logit") => true,
            Some("probability") => false,
            _ => anyhow::bail!("LOOM_RERANK_SCORE must be probability or logit"),
        };
        Ok(Self {
            ocr: role("OCR", "minicpm-ocr")?,
            metadata: role("METADATA", "")?,
            embedding,
            rerank,
            space,
            concurrency,
            logits,
            #[cfg(feature = "test-fixtures")]
            fixture_base: base,
        })
    }

    pub fn select(&self, input: &Overrides, loading: bool) -> Result<Self> {
        let mut next = self.clone();
        // Switching an existing installation back to a legacy endpoint must
        // still allow startup. Its saved selection is dormant until migration.
        let selectable = |endpoint: &Endpoint| -> Result<bool> {
            ensure!(
                loading || !endpoint.legacy,
                "Legacy providers select their own models"
            );
            Ok(!endpoint.legacy)
        };
        if let Some(ocr) = &input.ocr {
            if selectable(&self.ocr)? {
                next.ocr.model = name(ocr.clone())?;
            }
        }
        if let Some(metadata) = &input.metadata {
            if selectable(&self.metadata)? {
                next.metadata.model = if metadata.is_empty() {
                    String::new()
                } else {
                    name(metadata.clone())?
                };
            }
        }
        if let Some(embedding) = &input.embedding {
            if selectable(&self.embedding)? {
                ensure!(
                    [&embedding.query_prefix, &embedding.passage_prefix]
                        .into_iter()
                        .flatten()
                        .all(|s| s.len() <= 4096 && !s.contains('\0')),
                    "Embedding prefixes must contain at most 4096 bytes and no NUL"
                );
                next.embedding.model = name(embedding.model.clone())?;
                // Never carry a deployment's explicit ID, width or instructions
                // across a change to a different provider alias.
                let same = self.embedding.model == embedding.model;
                next.space = embedding.resolve(same.then_some(&self.space))?;
            }
        }
        if let Some(rerank) = &input.rerank {
            if selectable(&self.rerank)? {
                next.rerank.model = if rerank.model.is_empty() {
                    String::new()
                } else {
                    name(rerank.model.clone())?
                };
                if let Some(score) = rerank.score {
                    next.logits = score == Score::Logit;
                }
            }
        }
        Ok(next)
    }

    pub fn settings(&self, overrides: &Overrides) -> Value {
        let mut effective = json!({
            "ocr": self.ocr.model,
            "metadata": self.metadata.model,
            "embedding": {
                "model": self.embedding.model,
                "dimensions": self.space.dimensions,
                "model_id": self.space.model_id,
                "query_prefix": self.space.query_prefix,
                "passage_prefix": self.space.passage_prefix
            },
            "rerank": {
                "model": self.rerank.model,
                "score": if self.logits { Score::Logit } else { Score::Probability }
            }
        });
        let mut legacy = Vec::new();
        for (role, endpoint) in [
            ("ocr", &self.ocr),
            ("metadata", &self.metadata),
            ("embedding", &self.embedding),
            ("rerank", &self.rerank),
        ] {
            if endpoint.legacy {
                legacy.push(role);
                effective.as_object_mut().unwrap().remove(role);
            }
        }
        json!({"effective":effective, "overrides":overrides, "legacy_roles":legacy})
    }

    pub fn legacy_refresh(&mut self, port: NonZeroU16) -> Result<()> {
        self.ocr = Endpoint {
            base: base_url(&format!("http://127.0.0.1:{port}/v1"), "LOOM_REFRESH_PORT")?,
            token: None,
            model: String::new(),
            legacy: true,
        };
        Ok(())
    }
}
