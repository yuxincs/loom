//! Only fixture IDs and one input at a time leave the Rust runner. All
//! scenario selection and expectations live here, including for UI clients.
use crate::corpus;
use anyhow::{ensure, Context, Result};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use std::{
    collections::{BTreeMap, BTreeSet},
    fs,
    path::Path,
};

pub const CREATED: &str = "$created";

// The parent validates one immutable selection and sends it to the Rust
// workers on stdin. Only individual inputs are forwarded to UI adapters.
#[derive(Deserialize, Serialize)]
pub struct Suite {
    pub scenarios: Vec<(String, Scenario)>,
    pub diagnostics: bool,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct Scenario {
    pub name: String,
    #[serde(default)]
    pub setup: bool,
    pub steps: Vec<Step>,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct Step {
    pub input: Input,
    pub output: Map<String, Value>,
}

#[derive(Deserialize, Serialize, Debug)]
#[serde(tag = "action", rename_all = "camelCase", deny_unknown_fields)]
pub enum Input {
    #[serde(skip_deserializing)]
    Start {
        ids: BTreeMap<String, i64>,
    },
    Search {
        query: String,
    },
    Open {
        document: String,
    },
    Read {},
    Collect {
        name: String,
    },
    CreateCollection {
        name: String,
        description: String,
    },
    Relaunch {},
    CheckCollection {
        name: String,
    },
    DeleteCollection {
        name: String,
    },
    Page {
        number: usize,
    },
    Reprocess {},
    Upload {
        file: String,
        #[serde(default)]
        title: String,
    },
    InspectScan {},
    CheckDuplicate {},
    Duplicates {},
    DeleteCreated {},
    Merge {
        documents: Vec<String>,
    },
    EditPages {
        order: Vec<usize>,
    },
}

impl Suite {
    pub fn load(ids: &[String], shared_only: bool) -> Result<Self> {
        let dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("../e2e/scenarios");
        let mut scenarios = Vec::new();
        for entry in fs::read_dir(&dir).context("find e2e/scenarios")? {
            let entry = entry?;
            let path = entry.path();
            if path.extension().is_none_or(|ext| ext != "json") {
                continue;
            }
            ensure!(
                entry.file_type()?.is_file(),
                "expected a scenario file at {}",
                path.display()
            );
            let id = path
                .file_stem()
                .and_then(|s| s.to_str())
                .context("invalid scenario filename")?;
            ensure!(
                id.split('-').all(|part| !part.is_empty()
                    && part
                        .bytes()
                        .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit())),
                "invalid scenario filename: {}",
                path.display()
            );
            let scenario: Scenario = serde_json::from_slice(&fs::read(&path)?)
                .with_context(|| format!("read e2e/scenarios/{id}.json"))?;
            ensure!(
                !scenario.name.trim().is_empty() && !scenario.steps.is_empty(),
                "empty scenario {id}"
            );
            scenario
                .validate()
                .with_context(|| format!("invalid scenario {id}"))?;
            scenarios.push((id.to_owned(), scenario));
        }
        ensure!(
            scenarios.iter().filter(|(_, s)| s.setup).count() == 1,
            "exactly one scenario must have setup=true"
        );
        scenarios.sort_by(|(a, x), (b, y)| y.setup.cmp(&x.setup).then(a.cmp(b)));
        for id in ids {
            ensure!(
                scenarios.iter().any(|(name, _)| name == id),
                "unknown scenario '{id}'. Run cargo e2e --list"
            );
        }
        if !ids.is_empty() {
            scenarios.retain(|(name, s)| s.setup || ids.contains(name));
        }
        Ok(Self {
            scenarios,
            diagnostics: ids.is_empty() && !shared_only,
        })
    }
}

impl Scenario {
    fn validate(&self) -> Result<()> {
        if self.setup {
            let mut files: BTreeSet<_> = corpus::files().collect();
            for (i, step) in self.steps.iter().enumerate() {
                let Input::Upload { file, .. } = &step.input else {
                    anyhow::bail!("setup step {} must upload a corpus file", i + 1);
                };
                ensure!(
                    files.remove(file.as_str()),
                    "unexpected or repeated setup file {file}"
                );
            }
            ensure!(files.is_empty(), "missing setup uploads: {files:?}");
        }
        let mut created = false;
        for (i, step) in self.steps.iter().enumerate() {
            step.validate(&mut created)
                .with_context(|| format!("step {} {:?}", i + 1, step.input))?;
        }
        ensure!(!created, "deleteCreated must remove the temporary document");
        Ok(())
    }
}

impl Step {
    fn validate(&self, created: &mut bool) -> Result<()> {
        use Input::*;
        ensure!(
            !self.output.is_empty(),
            "supply at least one expected output"
        );
        match &self.input {
            Upload { file, .. } if file != corpus::SCAN => {
                ensure!(corpus::alias(file).is_some(), "unknown upload file {file}");
            }
            Upload { .. } if *created => {}
            Upload { .. } | Merge { .. } => {
                ensure!(
                    !*created,
                    "only one temporary document may be open at a time"
                );
                *created = true;
            }
            EditPages { .. } | InspectScan {} | CheckDuplicate {} => {
                ensure!(*created, "step needs a temporary document")
            }
            DeleteCreated {} => {
                ensure!(*created, "no temporary document to delete");
                *created = false;
            }
            _ => {}
        }
        let allowed: &[&str] = match &self.input {
            Start { .. } | Relaunch {} | DeleteCreated {} | DeleteCollection { .. } => &["count"],
            Search { .. } => &["document", "textContains"],
            Open { .. } => &["document", "title", "textContains", "image"],
            Reprocess {} | Merge { .. } | EditPages { .. } => &["document", "title"],
            Read {} => &["textContains", "image"],
            Collect { .. } | CreateCollection { .. } => &["collection"],
            CheckCollection { .. } | Duplicates {} => &["documents", "count"],
            Page { .. } => &["page"],
            Upload { .. } => &["document", "title", "duplicate"],
            InspectScan {} => &["orientation", "originalOrientation"],
            CheckDuplicate {} => &["document"],
        };
        let known = |name: &str| {
            ensure!(
                corpus::contains(name) || (*created && name == CREATED),
                "unknown document {name}"
            );
            Ok::<_, anyhow::Error>(())
        };
        for (field, value) in &self.output {
            ensure!(
                allowed.contains(&field.as_str()),
                "unknown output {field}, expected one of {allowed:?}"
            );
            let valid = match field.as_str() {
                "count" => value.is_u64(),
                "page" => value.as_u64().is_some_and(|n| n > 0),
                "duplicate" => value.is_boolean(),
                "orientation" | "originalOrientation" => {
                    matches!(value.as_str(), Some("portrait" | "landscape" | "square"))
                }
                "document" => {
                    known(value.as_str().context("expected a document name")?)?;
                    continue;
                }
                "documents" => {
                    let docs = value.as_array().context("expected document names")?;
                    let mut seen = BTreeSet::new();
                    for name in docs {
                        let name = name.as_str().context("expected a document name")?;
                        known(name)?;
                        ensure!(seen.insert(name), "repeated document {name}");
                    }
                    if let Some(count) = self.output.get("count") {
                        ensure!(count == docs.len(), "count disagrees with documents");
                    }
                    continue;
                }
                _ => value.as_str().is_some_and(|s| !s.trim().is_empty()),
            };
            ensure!(valid, "invalid expected {field} {value}");
        }
        match &self.input {
            Open { document } => known(document)?,
            Merge { documents } => {
                ensure!(
                    documents.len() >= 2
                        && documents.iter().collect::<BTreeSet<_>>().len() == documents.len(),
                    "merge requires distinct documents"
                );
                for doc in documents {
                    ensure!(corpus::contains(doc), "unknown source {doc}");
                }
            }
            EditPages { order } => ensure!(
                !order.is_empty()
                    && !order.contains(&0)
                    && order.iter().collect::<BTreeSet<_>>().len() == order.len(),
                "invalid page order"
            ),
            Page { number } => ensure!(*number > 0, "page numbers start at one"),
            _ => {}
        }
        Ok(())
    }
}
