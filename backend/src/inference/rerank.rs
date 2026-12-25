//! Rebuild one score per input, independent of provider result ordering.
use anyhow::{ensure, Context, Result};
use serde::Deserialize;

#[derive(Deserialize)]
struct Hit {
    index: usize,
    relevance_score: Option<f64>,
    score: Option<f64>,
}
#[derive(Deserialize)]
pub struct Ranking {
    results: Vec<Hit>,
}

impl Ranking {
    pub fn scores(self, count: usize, legacy: bool, logits: bool) -> Result<Vec<f64>> {
        ensure!(self.results.len() == count, "Missing reranker scores");
        let mut scores = vec![None; count];
        for row in self.results {
            let score = if legacy {
                row.score
            } else {
                row.relevance_score
            }
            .context("Missing relevance score")?;
            ensure!(
                row.index < count && score.is_finite(),
                "Invalid reranker result"
            );
            // Collection thresholds are calibrated on logits. Map saturated
            // probabilities to finite endpoints and preserve input ordering.
            let score = if logits {
                score
            } else {
                ensure!((0.0..=1.0).contains(&score), "Invalid reranker probability");
                match score {
                    0.0 => f64::MIN,
                    1.0 => f64::MAX,
                    p => p.ln() - (-p).ln_1p(),
                }
            };
            ensure!(
                scores[row.index].replace(score).is_none(),
                "Duplicate reranker index"
            );
        }
        Ok(scores.into_iter().flatten().collect())
    }
}
