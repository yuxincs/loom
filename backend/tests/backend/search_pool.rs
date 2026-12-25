//! Exercise the search cutoff and compatibility with smaller provider limits.
use crate::{
    corpus::{stamp, Document},
    harness::{Backend, Library},
};
use anyhow::{ensure, Context, Result};
use axum::{extract::State, http::StatusCode, routing::post, Json, Router};
use serde_json::{json, Value};
use std::sync::{Arc, Mutex};
use tokio::{
    sync::oneshot,
    time::{sleep, timeout, Duration},
};

#[derive(Default)]
struct Ranker {
    requests: Vec<Vec<u8>>,
    small: bool,
    fail_last: bool,
    pause_last: Option<oneshot::Sender<crate::models::Release>>,
    legacy: bool,
}

async fn score(
    State(state): State<Arc<Mutex<Ranker>>>,
    Json(body): Json<Value>,
) -> Result<Json<Value>, StatusCode> {
    if body["query"] != "volume" {
        return Err(StatusCode::BAD_REQUEST);
    }
    let numbers = body["documents"]
        .as_array()
        .ok_or(StatusCode::BAD_REQUEST)?
        .iter()
        .map(|doc| {
            doc.as_str()?
                .lines()
                .next()?
                .strip_prefix("Volume ")?
                .parse::<u8>()
                .ok()
        })
        .collect::<Option<Vec<_>>>()
        .ok_or(StatusCode::BAD_REQUEST)?;
    let (delay_first, pause) = {
        let mut state = state.lock().unwrap();
        state.requests.push(numbers.clone());
        let delay_first = state.pause_last.is_some() && numbers.first() == Some(&1);
        let pause = if numbers.last() == Some(&50) {
            state.pause_last.take()
        } else {
            None
        };
        (delay_first, pause)
    };
    if delay_first {
        sleep(Duration::from_millis(350)).await;
    }
    if let Some(arrived) = pause {
        let (release, wait) = oneshot::channel();
        let _ = arrived.send(release);
        let _ = wait.await;
    }
    let state = state.lock().unwrap();
    if state.legacy {
        if body.get("model").is_some() || numbers.len() > 10 {
            return Err(StatusCode::BAD_REQUEST);
        }
        let results = numbers
            .iter()
            .enumerate()
            .rev()
            .map(|(index, n)| json!({"index":index,"score":n}))
            .collect::<Vec<_>>();
        return Ok(Json(json!({"model_id":"fixture/v1","results":results})));
    }
    if body["model"] != "bge-reranker-v2-m3" {
        return Err(StatusCode::BAD_REQUEST);
    }
    if state.small && numbers.len() > 10 {
        return Err(StatusCode::PAYLOAD_TOO_LARGE);
    }
    if state.fail_last && numbers.contains(&50) {
        return Err(StatusCode::SERVICE_UNAVAILABLE);
    }
    // Scores are comparable across requests, even when each starts at index 0.
    let results = numbers
        .iter()
        .enumerate()
        .rev()
        .map(|(index, &n)| json!({"index":index, "relevance_score":f64::from(n)/100.0}))
        .collect::<Vec<_>>();
    Ok(Json(json!({"results":results})))
}

async fn search(app: &Backend, offset: usize, limit: usize) -> Result<Vec<String>> {
    let result = app
        .search(json!({"q":"volume", "semantic":true, "offset":offset, "limit":limit}))
        .await?;
    ensure!(result["total"] == 52);
    result["documents"]
        .as_array()
        .context("search results")?
        .iter()
        .map(|doc| Ok(doc["title"].as_str().context("volume title")?.to_owned()))
        .collect()
}

pub async fn run(lib: &Library) -> Result<()> {
    let ranker = Arc::new(Mutex::new(Ranker::default()));
    let routes = Router::new().route("/v1/rerank", post(score).with_state(ranker.clone()));
    let listener = tokio::net::TcpListener::bind(("127.0.0.1", 0)).await?;
    let url = format!("http://{}/v1", listener.local_addr()?);
    let mut service = tokio::task::JoinSet::new();
    service.spawn(async move { axum::serve(listener, routes).await });
    let app = Backend::configured(
        lib.root.join("search-pool"),
        &lib.runtime.url,
        &[("LOOM_RERANK_URL", &url)],
    )
    .await?;

    // Every volume lists the entire series. The fixture embeds the same set
    // of words for each one, so the retrieval order is upload order.
    let series = (1..=52)
        .map(|n| format!("{n:02}"))
        .collect::<Vec<_>>()
        .join(" ");
    let mut docs = Vec::new();
    for n in 1..=52 {
        let title = format!("Volume {n:02}");
        docs.push(Document {
            name: format!("volume-{n}.png"),
            bytes: stamp([n, 80, 140])?,
            record: json!({"pages":1, "markdown":format!("{title}\nSeries: {series}")}),
            title,
        });
    }
    lib.fixtures(
        &docs
            .iter()
            .map(|d| (d.key(), d.record.clone()))
            .collect::<Vec<_>>(),
    )?;
    for doc in &docs {
        app.upload(doc).await?;
    }
    app.wait(docs.len(), 30).await?;
    lib.fixtures(&[])?;

    let requests = || std::mem::take(&mut ranker.lock().unwrap().requests);
    let pool = (1..=50).collect::<Vec<u8>>();
    let ranges = json!({
        "first":search(&app, 0, 2).await?,
        "middle":search(&app, 20, 2).await?,
        "boundary":search(&app, 49, 3).await?,
    });
    insta::assert_json_snapshot!("ranges", ranges);
    ensure!(requests() == vec![pool.clone(); 3]);
    ensure!(search(&app, 50, 2).await? == ["Volume 51", "Volume 52"]);
    ensure!(requests().is_empty());

    let mut expected = docs.iter().map(|d| d.title.clone()).collect::<Vec<_>>();
    // An outage is not a signal to retry the same data in smaller batches.
    ranker.lock().unwrap().fail_last = true;
    ensure!(search(&app, 0, 52).await? == expected);
    ensure!(requests().as_slice() == std::slice::from_ref(&pool));

    *ranker.lock().unwrap() = Ranker {
        small: true,
        ..Default::default()
    };
    let batches = pool.chunks(10).map(<[u8]>::to_vec).collect::<Vec<_>>();
    expected[..50].reverse();
    ensure!(search(&app, 0, 52).await? == expected);
    let calls = requests();
    ensure!(calls.first() == Some(&pool) && calls[1..] == batches);

    // A failure after four successful batches must discard every partial score.
    ranker.lock().unwrap().fail_last = true;
    expected[..50].reverse();
    ensure!(search(&app, 0, 52).await? == expected);
    ensure!(
        requests() == batches,
        "the provider limit was not remembered"
    );

    // Spend part of the budget on embedding and again on the first batch.
    // Neither reranking nor the remaining batches get a fresh deadline.
    let embed = lib.runtime.embeddings.pause_next();
    let (pause, arrived) = oneshot::channel();
    *ranker.lock().unwrap() = Ranker {
        small: true,
        pause_last: Some(pause),
        ..Default::default()
    };
    // 1,600 ms of work plus 200 ms of loopback and scheduling tolerance.
    let (result, held) = timeout(Duration::from_millis(1800), async {
        tokio::join!(search(&app, 1, 51), async {
            let release = embed.await?;
            sleep(Duration::from_millis(350)).await;
            ensure!(release.send(()).is_ok(), "embedding cancelled too soon");
            arrived.await.context("final batch not reached")
        })
    })
    .await
    .context("stalled reranking exceeded the shared search budget")?;
    ensure!(result? == expected[1..] && requests() == batches);
    timeout(Duration::from_millis(500), held?.closed())
        .await
        .context("timed-out reranking request remained open")?;
    app.audit()?;
    let root = app.root.clone();
    app.stop();

    // On a fresh legacy client, even the first request must fit the old limit.
    *ranker.lock().unwrap() = Ranker {
        legacy: true,
        ..Default::default()
    };
    let legacy = Backend::legacy(
        root,
        url.strip_suffix("/v1").unwrap(),
        &[("LOOM_EMBEDDING_URL", &lib.runtime.url)],
    )
    .await?;
    expected[..50].reverse();
    ensure!(search(&legacy, 0, 52).await? == expected);
    ensure!(requests() == batches);
    legacy.audit()?;
    println!("ok   full search pool, range boundary and ten-document provider fallback");
    Ok(())
}
