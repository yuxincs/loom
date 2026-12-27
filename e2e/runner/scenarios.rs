//! One executor and one set of comparisons for every client. Drivers supply
//! observations from the real interaction. They never receive the answer key.
use super::{
    driver::Remote,
    harness::Library,
    plan::{Input, Step, Suite, CREATED},
};
use crate::{corpus, http};
use anyhow::{ensure, Context, Result};
use serde_json::Value;
use std::time::Instant;

pub(super) enum Driver<'a> {
    Http(http::Session),
    Ui(&'a mut Remote),
}

impl Driver<'_> {
    async fn perform(&mut self, lib: &mut Library, scenario: &str, input: &Input) -> Result<Value> {
        match self {
            Self::Http(session) => session.perform(lib, input).await,
            Self::Ui(remote) => remote.perform(scenario, input).await,
        }
    }
}

pub(super) async fn run(
    target: &str,
    lib: &mut Library,
    suite: &Suite,
    mut driver: Driver<'_>,
) -> Result<()> {
    for (id, scenario) in &suite.scenarios {
        let start = Instant::now();
        super::report::record(&lib.root, target, id, None)?;
        let initial = driver
            .perform(
                lib,
                &scenario.name,
                &Input::Start {
                    ids: lib.ids.clone(),
                },
            )
            .await
            .with_context(|| format!("[{target}] {id}: open library"))?;
        ensure!(
            initial["count"] == lib.ids.len(),
            "[{target}] {id}: unexpected initial document count {initial}"
        );
        let mut state = State::default();
        for (i, step) in scenario.steps.iter().enumerate() {
            let input = &step.input;
            let context = || format!("[{target}] {id} step {}: {input:?}", i + 1);
            let before = if matches!(input, Input::Reprocess {}) {
                Some(ocr_count(lib).await?)
            } else {
                None
            };
            let mut observed = driver
                .perform(lib, &scenario.name, input)
                .await
                .with_context(context)?;
            // Opening may also assert the visible OCR. Use the same Read
            // action as an explicit read step without revealing any answers.
            if matches!(input, Input::Open { .. })
                && (step.output.contains_key("textContains") || step.output.contains_key("image"))
            {
                let mut content = driver
                    .perform(lib, &scenario.name, &Input::Read {})
                    .await
                    .with_context(context)?;
                for key in ["text", "images"] {
                    observed[key] = content[key].take();
                }
            }
            state.check(lib, step, &observed).with_context(context)?;
            if let Some(previous) = before {
                ensure!(
                    ocr_count(lib).await? > previous,
                    "[{target}] {id} did not perform OCR"
                );
            }
            if matches!(
                input,
                Input::Upload { .. }
                    | Input::Merge { .. }
                    | Input::EditPages { .. }
                    | Input::Reprocess {}
            ) {
                lib.backend
                    .wait(lib.ids.len() + usize::from(state.created.is_some()), 30)
                    .await
                    .with_context(context)?;
            }
        }
        lib.verify_corpus()
            .await
            .with_context(|| format!("[{target}] {id} did not restore the library"))?;
        if scenario.setup {
            // Platform diagnostics load the map only after the setup has
            // verified the bytes and OCR for every observed ID.
            let tmp = lib.root.join("plan.new");
            std::fs::write(
                &tmp,
                serde_json::to_vec(&serde_json::json!({"documents":lib.ids}))?,
            )?;
            std::fs::rename(tmp, lib.root.join("plan.json"))?;
        }
        super::report::record(&lib.root, target, id, Some(start.elapsed().as_secs_f64()))?;
        println!(
            "[{target}] passed {id} ({} steps, {:.2}s)",
            scenario.steps.len(),
            start.elapsed().as_secs_f64()
        );
    }
    Ok(())
}

async fn ocr_count(lib: &Library) -> Result<u64> {
    lib.backend.json("/metrics").await?["metrics"]
        .as_array()
        .context("metrics")?
        .iter()
        .find(|metric| metric["name"] == "ocr")
        .and_then(|metric| metric["count"].as_u64())
        .context("OCR count")
}

#[derive(Default)]
struct State {
    created: Option<i64>,
}

impl State {
    fn alias<'a>(&self, lib: &'a Library, actual: &Value) -> Result<&'a str> {
        let id = actual
            .as_i64()
            .context("driver did not return a document ID")?;
        if self.created == Some(id) {
            return Ok(CREATED);
        }
        lib.ids
            .iter()
            .find_map(|(name, &value)| (id == value).then_some(name.as_str()))
            .with_context(|| format!("unrecognized document ID {id}"))
    }

    fn check(&mut self, lib: &mut Library, step: &Step, observed: &Value) -> Result<()> {
        if matches!(step.input, Input::Upload { .. } | Input::Merge { .. }) {
            let id = observed["document"]
                .as_i64()
                .context("missing uploaded or merged ID")?;
            ensure!(id > 0, "invalid document ID {id}");
            let name = match &step.input {
                Input::Upload { file, .. } => corpus::alias(file),
                _ => None,
            };
            if let Some(name) = name {
                if let Some(existing) = lib.ids.get(name) {
                    ensure!(
                        *existing == id,
                        "repeated upload of {name} returned a different ID"
                    );
                } else {
                    ensure!(
                        !lib.ids.values().any(|&v| v == id),
                        "another fixture already has ID {id}"
                    );
                    lib.ids.insert(name.to_owned(), id);
                }
            } else {
                ensure!(
                    !lib.ids.values().any(|&v| v == id),
                    "expected a copy, got fixture ID {id}"
                );
                ensure!(
                    *self.created.get_or_insert(id) == id,
                    "repeated upload returned a different ID"
                );
            }
        }
        for (field, expected) in &step.output {
            let actual = match field.as_str() {
                "textContains" => {
                    let text = observed["text"].as_str().context("missing observed text")?;
                    let needle = expected.as_str().context("expected text")?;
                    ensure!(
                        text.contains(needle),
                        "missing {needle:?} in {:?}",
                        text.chars().take(300).collect::<String>()
                    );
                    continue;
                }
                "image" => {
                    let images = observed["images"]
                        .as_array()
                        .context("missing observed image labels")?;
                    ensure!(
                        images.contains(expected),
                        "missing image {expected}, observed {images:?}"
                    );
                    continue;
                }
                "document" => Value::from(self.alias(lib, &observed[field])?),
                "documents" => {
                    // Membership is a set. A duplicate in the UI must still fail.
                    let mut actual = observed[field]
                        .as_array()
                        .context("missing documents")?
                        .iter()
                        .map(|id| self.alias(lib, id))
                        .collect::<Result<Vec<_>>>()?;
                    let mut names = expected
                        .as_array()
                        .context("document names")?
                        .iter()
                        .map(|name| name.as_str().context("name"))
                        .collect::<Result<Vec<_>>>()?;
                    names.sort_unstable();
                    actual.sort_unstable();
                    ensure!(
                        names == actual,
                        "expected documents {names:?}, observed {actual:?}"
                    );
                    continue;
                }
                _ => observed[field].clone(),
            };
            ensure!(
                actual == *expected,
                "expected {field} {expected}, observed {actual}"
            );
        }
        if matches!(step.input, Input::DeleteCreated {}) {
            self.created = None;
        }
        Ok(())
    }
}
