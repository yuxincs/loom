//! A collection is manual until it has a description. Explicit choices win
//! over automatic matches, including a response still in flight.
mod matching;
pub use matching::worker;

use crate::{bad, App, Failure, Reply};
use anyhow::Result;
use axum::{
    extract::{rejection::JsonRejection, Path, State},
    http::StatusCode,
    response::IntoResponse,
    routing::{get, put},
    Json, Router,
};
use rusqlite::{params, Connection, OptionalExtension, Row, Transaction, TransactionBehavior};
use serde::Deserialize;
use serde_json::{json, Value};

pub fn init(c: &Connection) -> Result<()> {
    c.execute_batch(include_str!("collections.sql"))?;
    Ok(())
}

pub fn routes() -> Router<App> {
    Router::new()
        .route("/collections", get(list).post(create))
        .route("/collections/{id}", put(update).delete(delete))
        .route(
            "/collections/{id}/documents/{documentId}",
            put(add_document).delete(remove_document),
        )
}

// Called inside the same transaction as publication, import or replacement.
// An unchanged OCR result never reaches this point.
pub fn queue_document(tx: &Transaction, document: i64) -> Result<()> {
    tx.execute(
        "DELETE FROM collection_jobs WHERE document_id=?",
        [document],
    )?;
    tx.execute(
        "DELETE FROM collection_members WHERE document_id=? AND source='automatic'",
        [document],
    )?;
    tx.execute(
        "INSERT INTO collection_jobs(collection_id,document_id)
         SELECT id,?1 FROM collections c WHERE description IS NOT NULL
           AND NOT EXISTS (SELECT 1 FROM collection_members
                           WHERE collection_id=c.id AND document_id=?1)",
        [document],
    )?;
    Ok(())
}

pub fn ids(c: &Connection, document: i64) -> Result<Value> {
    let mut statement = c.prepare_cached(
        "SELECT collection_id FROM collection_members
         WHERE document_id=? AND source<>'excluded' ORDER BY collection_id",
    )?;
    let ids = statement
        .query_map([document], |row| row.get::<_, i64>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    Ok(json!(ids))
}

fn summary(r: &Row<'_>) -> rusqlite::Result<Value> {
    Ok(json!({
        "id": r.get::<_,i64>("id")?,
        "name": r.get::<_,String>("name")?,
        "description": r.get::<_,Option<String>>("description")?,
        "count": r.get::<_,usize>("member_count")?,
        "pending": r.get::<_,usize>("pending")?
    }))
}

async fn list(State(app): State<App>) -> Reply {
    let collections = app
        .db(|c| {
            let mut stmt =
                c.prepare("SELECT * FROM collection_summary ORDER BY name COLLATE NOCASE,id")?;
            let rows = stmt
                .query_map([], summary)?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            Ok(rows)
        })
        .await?;
    Ok(Json(json!({"collections":collections})).into_response())
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Input {
    name: String,
    description: Option<String>,
}
type Body = Result<Json<Input>, JsonRejection>;

async fn create(State(app): State<App>, body: Body) -> Reply {
    save(app, None, body).await
}

async fn update(State(app): State<App>, Path(id): Path<i64>, body: Body) -> Reply {
    save(app, Some(id), body).await
}

fn not_found() -> Failure {
    Failure(StatusCode::NOT_FOUND, "Collection not found".into())
}

// Only description changes invalidate comparisons. A rename costs no AI work.
fn reset_matches(tx: &Transaction, id: i64, smart: bool) -> Result<()> {
    tx.execute("DELETE FROM collection_jobs WHERE collection_id=?", [id])?;
    if smart {
        tx.execute(
            "DELETE FROM collection_members WHERE collection_id=? AND source='automatic'",
            [id],
        )?;
        tx.execute(
            "INSERT INTO collection_jobs(collection_id,document_id)
             SELECT ?1,id FROM documents d WHERE status='ready'
             AND NOT EXISTS (SELECT 1 FROM collection_members
                             WHERE collection_id=?1 AND document_id=d.id)",
            [id],
        )?;
    } else {
        // Turning matching off keeps the current set as a manual collection.
        tx.execute(
            "DELETE FROM collection_members WHERE collection_id=? AND source='excluded'",
            [id],
        )?;
        tx.execute(
            "UPDATE collection_members SET source='manual' WHERE collection_id=? AND source='automatic'",
            [id],
        )?;
    }
    Ok(())
}

async fn save(app: App, id: Option<i64>, body: Body) -> Reply {
    let Json(input) =
        body.map_err(|_| bad("Expected a collection name and optional description"))?;
    let name = input.name.trim().to_owned();
    let description = input
        .description
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned);
    if !(1..=100).contains(&name.chars().count()) || name.contains('\0') {
        return Err(bad("Use a collection name of 1 to 100 characters"));
    }
    if description
        .as_ref()
        .is_some_and(|s| s.chars().count() > 1500 || s.contains('\0'))
    {
        return Err(bad("Use a description of at most 1500 characters"));
    }
    let wake = app.collection_wake.clone();
    let collection = app
        .request_db(move |c| {
            let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
            let old = if let Some(id) = id {
                tx.query_row(
                    "SELECT description FROM collections WHERE id=?",
                    [id],
                    |r| r.get::<_, Option<String>>(0),
                )
                .optional()?
                .ok_or_else(not_found)?
            } else {
                None
            };
            if tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM collections WHERE name=? AND id IS NOT ?)",
                params![name, id],
                |r| r.get::<_, bool>(0),
            )? {
                return Err(Failure(
                    StatusCode::CONFLICT,
                    "That collection name is already in use".into(),
                ));
            }
            let key = if let Some(id) = id {
                tx.execute(
                    "UPDATE collections SET name=?,description=? WHERE id=?",
                    params![name, description, id],
                )?;
                id
            } else {
                tx.execute(
                    "INSERT INTO collections(name,description) VALUES(?,?)",
                    params![name, description],
                )?;
                tx.last_insert_rowid()
            };
            if old != description {
                reset_matches(&tx, key, description.is_some())?;
            }
            let result = tx.query_row(
                "SELECT * FROM collection_summary WHERE id=?",
                [key],
                summary,
            )?;
            tx.commit()?;
            if old != description {
                wake.notify_one();
            }
            Ok(result)
        })
        .await?;
    let status = if id.is_some() {
        StatusCode::OK
    } else {
        StatusCode::CREATED
    };
    Ok((status, Json(collection)).into_response())
}

async fn delete(State(app): State<App>, Path(id): Path<i64>) -> Reply {
    let deleted = app
        .db(move |c| Ok(c.execute("DELETE FROM collections WHERE id=?", [id])?))
        .await?;
    if deleted == 0 {
        return Err(not_found());
    }
    Ok(StatusCode::NO_CONTENT.into_response())
}

async fn add_document(State(app): State<App>, Path((id, doc)): Path<(i64, i64)>) -> Reply {
    membership(app, id, doc, true).await
}

async fn remove_document(State(app): State<App>, Path((id, doc)): Path<(i64, i64)>) -> Reply {
    membership(app, id, doc, false).await
}

async fn membership(app: App, id: i64, doc: i64, include: bool) -> Reply {
    app.request_db(move |c| {
        let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
        let smart = tx
            .query_row(
                "SELECT description IS NOT NULL FROM collections WHERE id=?",
                [id],
                |row| row.get::<_, bool>(0),
            )
            .optional()?
            .ok_or_else(not_found)?;
        if !tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM documents WHERE id=?)",
            [doc],
            |row| row.get::<_, bool>(0),
        )? {
            return Err(crate::missing());
        }
        tx.execute(
            "DELETE FROM collection_jobs WHERE collection_id=? AND document_id=?",
            [id, doc],
        )?;
        if include || smart {
            let source = if include { "manual" } else { "excluded" };
            tx.execute(
                "INSERT INTO collection_members(collection_id,document_id,source) VALUES(?,?,?)
                 ON CONFLICT(collection_id,document_id) DO UPDATE SET source=excluded.source",
                params![id, doc, source],
            )?;
        } else {
            tx.execute(
                "DELETE FROM collection_members WHERE collection_id=? AND document_id=?",
                [id, doc],
            )?;
        }
        tx.commit()?;
        Ok(())
    })
    .await?;
    Ok(StatusCode::NO_CONTENT.into_response())
}
