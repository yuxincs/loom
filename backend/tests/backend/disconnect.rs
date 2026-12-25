//! Exercise both sides of a broken search connection.
use crate::harness::{Backend, Library};
use anyhow::{bail, ensure, Context, Result};
use serde_json::{json, Value};
use tokio::time::{timeout, Duration};

const DEADLINE: Duration = Duration::from_secs(3);
const CANCEL_GRACE: Duration = Duration::from_millis(500);

pub async fn provider_disconnect(lib: &Library) -> Result<()> {
    let listener = tokio::net::TcpListener::bind(("127.0.0.1", 0)).await?;
    let address = listener.local_addr()?.to_string();
    let endpoint = format!("http://{address}/private-rerank-path");
    let app = Backend::configured(
        lib.root.join("dropped-provider"),
        &lib.runtime.url,
        &[("LOOM_RERANK_URL", &endpoint)],
    )
    .await?;
    let hotel = app.upload(lib.doc("hotel")).await?;
    app.upload(lib.doc("march")).await?;
    app.wait(2, 10).await?;

    // Drop the connection before any HTTP status arrives. Core should still
    // return the fused ranks and report the outage without the endpoint.
    let disconnect = async {
        drop(listener.accept().await?);
        Ok(())
    };
    let search = app.search(json!({"q":"lodging","semantic":true}));
    let (hits, ()) = timeout(DEADLINE, async { tokio::try_join!(search, disconnect) }).await??;
    ensure!(hits["total"] == 2 && hits["documents"][0]["id"] == hotel);
    let log = std::fs::read_to_string(app.root.join("backend.log"))?;
    ensure!(log.contains("Reranker unavailable"));
    for text in [&log, &hits.to_string()] {
        ensure!(
            !text.contains(&address) && !text.contains("private-rerank-path"),
            "provider endpoint leaked after disconnect"
        );
    }
    println!("ok   provider disconnect preserves search results and endpoint privacy");
    Ok(())
}

pub async fn stalled_embedding(lib: &Library) -> Result<()> {
    let before = lib.runtime.reranks.calls.lock().unwrap().len();
    let arrived = lib.runtime.embeddings.pause_next();
    // Keep the provider blocked until the search has returned its keyword hits.
    // 1,300 ms for the embedder plus 200 ms for local work and loopback.
    let (response, held) = timeout(Duration::from_millis(1500), async {
        tokio::join!(
            lib.backend
                .search(json!({"q":"VIOLET-71", "semantic":true})),
            arrived
        )
    })
    .await
    .context("stalled embedding exceeded the search budget")?;
    let hits = response?;
    ensure!(hits["total"] == 1 && hits["documents"][0]["id"] == lib.ids["bicycle"]);
    ensure!(lib.runtime.reranks.calls.lock().unwrap().len() == before);
    timeout(CANCEL_GRACE, held?.closed())
        .await
        .context("timed-out embedding request remained open")?;
    println!("ok   stalled embedding cancelled with keyword results in under two seconds");
    Ok(())
}

pub async fn upstream_disconnect(lib: &Library) -> Result<()> {
    let app = &lib.backend;
    let runtime = &lib.runtime;
    for stage in ["embedding", "rerank"] {
        for connection in ["keep-alive", "close"] {
            let send = || {
                app.search_request(json!({"q":"lodging", "semantic":true}))
                    .header("Connection", connection)
                    .timeout(DEADLINE)
                    .send()
            };
            let before = runtime.reranks.calls.lock().unwrap().len();
            let arrived = if stage == "embedding" {
                runtime.embeddings.pause_next()
            } else {
                runtime.reranks.pause_next()
            };
            let mut search = Box::pin(send());
            let mut peer = tokio::select! {
                reached=arrived=>reached?,
                _=&mut search=>bail!("{stage} {connection}: search ended before the model request"),
            };
            ensure!(!peer.is_closed());
            drop(search);
            timeout(CANCEL_GRACE, peer.closed())
                .await
                .with_context(|| {
                    format!("{stage} {connection}: model request survived client disconnect")
                })?;
            // Abandoning the embedding must also avoid the downstream rerank.
            ensure!(
                runtime.reranks.calls.lock().unwrap().len()
                    == before + usize::from(stage == "rerank")
            );
            let fresh = send().await?.error_for_status()?.json::<Value>().await?;
            ensure!(fresh["documents"][0]["id"] == lib.ids["hotel"]);
        }
    }
    println!("ok   cancelling public searches releases embedding and reranking requests");
    Ok(())
}
