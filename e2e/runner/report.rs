//! Keep live diagnostics on stderr and show one row per workflow on stdout.
//! Supervisors relay only timings and scenario IDs before removing their
//! temporary libraries. An interrupted row cannot be mistaken for a pass.
use crate::plan::Suite;
use anyhow::{ensure, Result};
use serde::{Deserialize, Serialize};
use std::{
    fs,
    io::{self, Seek, Write},
    path::Path,
    sync::Mutex,
};

#[derive(Serialize, Deserialize)]
struct Event {
    target: String,
    scenario: String,
    elapsed: Option<f64>,
}

const FILE: &str = "scenarios.jsonl";

pub fn record(root: &Path, target: &str, id: &str, elapsed: Option<f64>) -> Result<()> {
    let event = Event {
        target: target.into(),
        scenario: id.into(),
        elapsed,
    };
    let mut file = fs::OpenOptions::new()
        .create(true)
        .append(true)
        .open(root.join(FILE))?;
    writeln!(file, "{}", serde_json::to_string(&event)?)?;
    Ok(())
}

pub fn relay(root: &Path) -> Result<()> {
    let path = root.join(FILE);
    if path.exists() {
        io::copy(&mut fs::File::open(path)?, &mut io::stdout().lock())?;
    }
    Ok(())
}

#[derive(Default)]
pub struct Report(Mutex<Vec<Event>>);

impl Report {
    pub fn collect(&self, mut log: fs::File) -> Result<()> {
        log.rewind()?;
        let events = serde_json::Deserializer::from_reader(log)
            .into_iter::<Event>()
            .collect::<Result<Vec<_>, _>>()?;
        self.0.lock().unwrap().extend(events);
        Ok(())
    }

    pub fn show(&self, suite: &Suite, targets: &[&str]) -> Result<()> {
        let events = self.0.lock().unwrap();
        let width = suite
            .scenarios
            .iter()
            .map(|(id, _)| id.len())
            .max()
            .unwrap_or(0)
            .max(8);
        print!("\n{:<width$}", "Scenario");
        for target in targets {
            print!(" {target:>14}");
        }
        println!();
        let mut missing = 0;
        for (id, _) in &suite.scenarios {
            print!("{id:<width$}");
            for target in targets {
                let results: Vec<_> = events
                    .iter()
                    .filter(|e| e.target == *target && e.scenario == *id)
                    .map(|event| event.elapsed)
                    .collect();
                let cell = match results.as_slice() {
                    [None, Some(seconds)] => format!("PASS {seconds:.2}s"),
                    [] => {
                        missing += 1;
                        "not run".into()
                    }
                    _ => {
                        missing += 1;
                        "FAIL".into()
                    }
                };
                print!(" {cell:>14}");
            }
            println!();
        }
        ensure!(missing == 0, "{missing} scenario results failed or missing");
        Ok(())
    }
}
