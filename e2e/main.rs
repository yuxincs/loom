//! The single entry point for Loom's end-to-end suite.
#![forbid(unsafe_code)]

mod fixtures;
mod http;
mod ios;
mod runner;
mod web;

use fixtures::{corpus, models};
use runner::{harness, plan};

fn main() -> anyhow::Result<()> {
    runner::run()
}
