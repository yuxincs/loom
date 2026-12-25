//! Library-wide model selection. Operations clone a client once and never
//! hold a settings lock (or SQLite transaction) while calling a provider.
use super::{config::Overrides, Client};
use crate::{bad, embeddings::Model, App, Reply};
use anyhow::{Context, Result};
use axum::{
    extract::{rejection::JsonRejection, DefaultBodyLimit, State},
    response::IntoResponse,
    routing::get,
    Json, Router,
};
use rusqlite::{Connection, TransactionBehavior};
use serde_json::Value;
use std::sync::{Arc, RwLock};
use tokio_util::sync::CancellationToken;

struct Active {
    client: Client,
    overrides: Overrides,
    // Only legacy providers need network discovery. Standard providers have
    // a known vector space even before the first successful embedding.
    index: Option<Model>,
    indexing: CancellationToken,
    matching: CancellationToken,
}

impl Active {
    fn new(client: Client, overrides: Overrides) -> Self {
        Self {
            index: client.configured_model(),
            client,
            overrides,
            indexing: CancellationToken::new(),
            matching: CancellationToken::new(),
        }
    }
}

#[derive(Clone)]
pub struct Models {
    defaults: Client,
    active: Arc<RwLock<Active>>,
}

fn stored(c: &Connection) -> Result<Overrides> {
    let json: String = c.query_row("SELECT overrides FROM model_settings WHERE id=1", [], |r| {
        r.get(0)
    })?;
    Overrides::parse(serde_json::from_str(&json)?).context("Invalid saved model settings")
}

impl Models {
    pub fn from_env() -> Result<Self> {
        let defaults = Client::from_env()?;
        let active = Active::new(defaults.clone(), Overrides::default());
        Ok(Self {
            defaults,
            active: Arc::new(RwLock::new(active)),
        })
    }

    pub fn init(&self, c: &mut Connection) -> Result<()> {
        let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
        tx.execute_batch(
            "CREATE TABLE IF NOT EXISTS model_settings (
                id INTEGER PRIMARY KEY CHECK(id=1),
                overrides TEXT NOT NULL CHECK(json_valid(overrides) AND json_type(overrides)='object')
             );
             INSERT OR IGNORE INTO model_settings(id,overrides) VALUES(1,'{}');"
        )?;
        let overrides = stored(&tx)?;
        let active = Active::new(self.select(&overrides, true)?, overrides);
        if let Some(model) = &active.index {
            model.reconcile(&tx)?;
        }
        tx.commit()?;
        *self.active.write().unwrap() = active;
        Ok(())
    }

    // An independent refresh CLI can run alongside Core. Resolve each PDF
    // from SQLite so the next one observes changes made during the batch.
    pub fn for_refresh(&self, c: &Connection) -> Result<Client> {
        if !c.table_exists(None, "model_settings")? {
            return Ok(self.defaults.clone());
        }
        self.select(&stored(c)?, true)
    }

    fn select(&self, overrides: &Overrides, loading: bool) -> Result<Client> {
        let mut client = self.defaults.clone();
        client.config = Arc::new(self.defaults.config.select(overrides, loading)?);
        Ok(client)
    }

    pub fn client(&self) -> Client {
        self.active.read().unwrap().client.clone()
    }

    pub fn index(&self) -> Option<Model> {
        self.active.read().unwrap().index.clone()
    }

    pub fn indexing(&self) -> (Client, Option<Model>, CancellationToken) {
        let state = self.active.read().unwrap();
        (
            state.client.clone(),
            state.index.clone(),
            state.indexing.clone(),
        )
    }

    pub fn matching(&self) -> (Client, CancellationToken) {
        let state = self.active.read().unwrap();
        (state.client.clone(), state.matching.clone())
    }

    pub fn legacy_index(&self, index: Option<Model>) {
        let mut state = self.active.write().unwrap();
        debug_assert!(state.client.legacy_embedding());
        state.index = index;
    }

    fn response(&self) -> Value {
        let state = self.active.read().unwrap();
        state.client.config.settings(&state.overrides)
    }
}

pub fn routes() -> Router<App> {
    Router::new()
        .route("/settings/models", get(read).put(update))
        .layer(DefaultBodyLimit::max(64 * 1024))
}

async fn read(State(app): State<App>) -> Json<Value> {
    Json(app.models.response())
}

async fn update(State(app): State<App>, body: Result<Json<Value>, JsonRejection>) -> Reply {
    let Json(value) = body.map_err(|_| bad("Expected model settings as JSON"))?;
    let overrides = Overrides::parse(value).map_err(|_| bad("Invalid model settings"))?;
    let mut client = app
        .models
        .select(&overrides, false)
        .map_err(|e| bad(&e.to_string()))?;
    let json = serde_json::to_string(&overrides).context("Serialize model settings")?;
    let models = app.models.clone();
    let wake = app.wake.clone();
    let collections = app.collection_wake.clone();
    // Use the same SQLite writer for the saved settings and replacement
    // queue. Publish and signal in this closure even if the caller disconnects.
    let settings = app
        .db(move |c| {
            let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
            if tx.execute(
                "UPDATE model_settings SET overrides=?1 WHERE id=1 AND overrides<>?1",
                [json],
            )? == 0
            {
                return Ok(models.response());
            }
            let previous = models.client();
            let change_alias = previous.config.embedding.model != client.config.embedding.model;
            let change_ranker = !client.same_reranker(&previous);
            if change_ranker {
                // Start partially compared documents at the beginning. Keep
                // completed matches and all manual membership decisions.
                tx.execute(
                    "UPDATE collection_jobs SET next_ordinal=0 WHERE next_ordinal<>0",
                    [],
                )?;
                client.small_rerank_batches = Default::default();
            } else {
                client.small_rerank_batches = previous.small_rerank_batches;
            }
            let index = client.configured_model();
            let reindex = index.is_some() && index != models.index();
            if let Some(model) = &index {
                if reindex {
                    model.reconcile(&tx)?;
                }
            }
            let mut state = models.active.write().unwrap();
            tx.commit()?;
            // Drop superseded background requests promptly. Query-only changes
            // leave passage work running, and interactive searches keep their
            // original snapshot through the response.
            if reindex || change_alias {
                std::mem::take(&mut state.indexing).cancel();
            }
            if change_ranker {
                std::mem::take(&mut state.matching).cancel();
            }
            if index.is_some() {
                state.index = index;
            }
            state.client = client;
            state.overrides = overrides;
            let result = state.client.config.settings(&state.overrides);
            drop(state);
            wake.notify_one();
            if change_ranker {
                collections.notify_one();
            }
            Ok(result)
        })
        .await?;
    Ok(Json(settings).into_response())
}
