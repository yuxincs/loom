//! Shared journeys run through the public API, followed by HTTP-only regressions.
mod bm25;
mod collections;
mod disconnect;
mod duplicates;
mod editing;
mod filenames;
mod legacy;
mod library;
pub(super) mod mobile;
mod orientation;
pub(super) mod recognition;
mod recovery;
mod reprocess;
mod scenarios;
mod search_pool;
mod settings;

use crate::harness::Library;
use anyhow::Result;

pub use scenarios::run;

pub async fn regressions(lib: &Library) -> Result<()> {
    // Synchronous ordering includes setup and teardown. No tests share an
    // in-flight request. The destructive checks own a separate library.
    library::documents(lib).await?;
    library::search(lib).await?;
    library::metrics(lib).await?;
    library::models(lib).await?;
    settings::run(lib).await?;
    legacy::run(lib).await?;
    recognition::run(lib).await?;
    library::fallbacks(lib).await?;
    disconnect::provider_disconnect(lib).await?;
    disconnect::stalled_embedding(lib).await?;
    disconnect::upstream_disconnect(lib).await?;
    search_pool::run(lib).await?;
    bm25::run(lib).await?;
    duplicates::run(lib).await?;
    editing::run(lib).await?;
    filenames::run(lib).await?;
    orientation::run(lib).await?;
    reprocess::run(lib).await?;
    recovery::run(lib).await?;
    collections::run(lib).await?;
    mobile::run(lib).await?;
    lib.backend.audit()?;
    Ok(())
}
