//! Both UI adapters use the same action protocol. The endpoint lives only
//! in the worker, outside Loom's API. Its first POST acknowledges startup.
//! Every subsequent POST returns the observation for the previous action.
use super::{
    harness::Library,
    plan::{Input, Suite},
    scenarios::{self, Driver},
};
use anyhow::{bail, ensure, Context, Result};
use axum::{extract::State, http::StatusCode, routing::post, Json, Router};
use serde::Deserialize;
use serde_json::{json, Value};
use std::{
    process::{Command, Stdio},
    time::Duration,
};
use tokio::{
    net::TcpListener,
    sync::{mpsc, oneshot},
    time::timeout,
};

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Answer {
    seq: usize,
    result: Value,
}

struct Exchange {
    answer: Answer,
    reply: oneshot::Sender<Value>,
}

async fn exchange(
    State(tx): State<mpsc::Sender<Exchange>>,
    Json(answer): Json<Answer>,
) -> Result<Json<Value>, StatusCode> {
    let (reply, receive) = oneshot::channel();
    tx.try_send(Exchange { answer, reply })
        .map_err(|_| StatusCode::CONFLICT)?;
    receive.await.map(Json).map_err(|_| StatusCode::CONFLICT)
}

pub(super) struct Remote {
    target: String,
    requests: mpsc::Receiver<Exchange>,
    seq: usize,
    pending: Option<oneshot::Sender<Value>>,
}

impl Remote {
    async fn receive(&mut self, seconds: u64) -> Result<Value> {
        let next = timeout(Duration::from_secs(seconds), self.requests.recv())
            .await
            .with_context(|| format!("{} adapter timed out on action {}", self.target, self.seq))?
            .context("driver disconnected")?;
        ensure!(
            next.answer.seq == self.seq,
            "expected {} action {}, received reply {}",
            self.target,
            self.seq,
            next.answer.seq
        );
        self.pending = Some(next.reply);
        ensure!(
            next.answer.result.is_object(),
            "expected a driver observation"
        );
        Ok(next.answer.result)
    }

    fn reply(&mut self, message: Value) -> Result<()> {
        self.pending
            .take()
            .context("no waiting driver")?
            .send(message)
            .map_err(|_| anyhow::anyhow!("{} driver disconnected", self.target))
    }

    pub async fn perform(&mut self, scenario: &str, input: &Input) -> Result<Value> {
        self.seq += 1;
        self.reply(json!({"seq":self.seq,"scenario":scenario,"input":input}))?;
        self.receive(120).await
    }
}

pub async fn run(
    mut command: Command,
    target: &str,
    lib: &mut Library,
    suite: &Suite,
) -> Result<()> {
    let listener = TcpListener::bind(("127.0.0.1", 0)).await?;
    let secret = uuid::Uuid::new_v4();
    let endpoint = format!("http://{}/{secret}/{target}", listener.local_addr()?);
    let (tx, requests) = mpsc::channel(1);
    let app = Router::new()
        .route(&format!("/{secret}/{target}"), post(exchange))
        .with_state(tx);
    let variable = match target {
        "web" => "LOOM_DRIVER_URL",
        "iphone" | "ipad" => "TEST_RUNNER_LOOM_DRIVER_URL",
        _ => bail!("unknown UI target {target}"),
    };
    command.env(variable, endpoint).stdin(Stdio::null());
    let mut child = tokio::process::Command::from(command)
        .kill_on_drop(true)
        .spawn()
        .with_context(|| format!("launch {target}"))?;
    let drive = async {
        let mut remote = Remote {
            target: target.into(),
            requests,
            seq: 0,
            pending: None,
        };
        // A fresh simulator may take several minutes to boot and build.
        remote.receive(900).await?;
        scenarios::run(target, lib, suite, Driver::Ui(&mut remote)).await?;
        remote.reply(json!({"done":true}))
    };
    tokio::select! {
        result=drive=>result?,
        status=child.wait()=>bail!("{target} exited before completing the shared scenarios ({})",status?),
        result=axum::serve(listener,app)=>bail!("driver listener stopped ({result:?})"),
    }
    let status = child.wait().await?;
    ensure!(status.success(), "{target} client checks failed ({status})");
    Ok(())
}
