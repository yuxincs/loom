//! Shared language for end-user actions. Clients receive these exact steps
//! and the IDs returned by their own server, never hard-coded database IDs.
use crate::{corpus::Document, harness::Library};
use anyhow::{ensure, Context, Result};
use serde::{Deserialize, Serialize};
use std::{
    collections::{BTreeMap, BTreeSet},
    fs,
    io::Cursor,
};

#[derive(Serialize)]
pub struct Plan {
    pub documents: BTreeMap<String, i64>,
    pub scenarios: Vec<Scenario>,
    #[serde(skip)]
    pub scan: Document,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct Scenario {
    pub name: String,
    pub steps: Vec<Step>,
}

#[derive(Deserialize, Serialize, Debug)]
#[serde(tag = "action", rename_all = "camelCase", deny_unknown_fields)]
pub enum Step {
    Search {
        query: String,
        document: String,
        snippet: String,
    },
    Open {
        document: String,
    },
    Read {
        text: String,
        #[serde(skip_serializing_if = "Option::is_none")]
        image: Option<String>,
    },
    Collect {
        name: String,
    },
    Relaunch,
    CheckCollection {
        name: String,
        document: String,
    },
    DeleteCollection {
        name: String,
    },
    Page {
        number: usize,
    },
    Reprocess,
    Upload {
        title: String,
    },
    CheckDuplicate {
        document: String,
    },
    RepeatUpload {
        title: String,
    },
    DeleteCreated,
    Merge {
        documents: Vec<String>,
        title: String,
    },
    EditPages {
        order: Vec<usize>,
        title: String,
    },
}

impl Plan {
    pub fn prepare(lib: &Library) -> Result<Self> {
        let scenarios: Vec<Scenario> = serde_json::from_str(include_str!("scenarios.json"))
            .context("read e2e/scenarios.json")?;
        ensure!(!scenarios.is_empty(), "empty shared suite");
        let mut names = BTreeSet::new();
        for scenario in &scenarios {
            ensure!(
                !scenario.name.trim().is_empty()
                    && names.insert(&scenario.name)
                    && !scenario.steps.is_empty(),
                "duplicate or empty scenario: {}",
                scenario.name
            );
            for step in &scenario.steps {
                let docs = match step {
                    Step::Search { document, .. }
                    | Step::Open { document }
                    | Step::CheckCollection { document, .. }
                    | Step::CheckDuplicate { document } => std::slice::from_ref(document),
                    Step::Merge { documents, .. } => documents.as_slice(),
                    _ => &[],
                };
                for doc in docs {
                    ensure!(
                        lib.ids.contains_key(doc),
                        "unknown test document {doc} in {}",
                        scenario.name
                    );
                }
            }
        }

        // Same text, different pixels. The second upload of this scan must
        // resolve to the copy created by the first without replacing its title.
        let mut scan = lib.doc("january").clone();
        let mut output = Cursor::new(Vec::new());
        image::load_from_memory(&scan.bytes)?
            .rotate90()
            .write_to(&mut output, image::ImageFormat::Png)?;
        scan.bytes = output.into_inner();
        scan.name = "scan.png".into();
        scan.record["page_corrections"] = serde_json::json!([{
            "page": 1, "clockwise": 270, "confidence": 0.99, "deskew": 0.0
        }]);
        ensure!(lib.docs.iter().all(|doc| doc.bytes != scan.bytes));
        lib.fixtures(&[(scan.key(), scan.record.clone())])?;
        fs::write(lib.root.join("scan.png"), &scan.bytes)?;
        let plan = Self {
            documents: lib.ids.clone(),
            scenarios,
            scan,
        };
        fs::write(lib.root.join("plan.json"), serde_json::to_vec(&plan)?)?;
        Ok(plan)
    }
}
