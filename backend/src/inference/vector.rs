//! Embedding format and transform shared by Loom and its local benchmarks.
use serde::Deserialize;

pub(crate) const QUERY_PREFIX: &str =
    "Instruct: Given a search query, retrieve relevant documents that answer the query\nQuery: ";

#[derive(Deserialize)]
pub(crate) struct Vector {
    pub index: usize,
    pub embedding: Vec<f32>,
}

// Use f64 for both the norm and division, rounding only the stored components.
pub(crate) fn normalized(mut values: Vec<f32>) -> Option<Vec<f32>> {
    let norm = values
        .iter()
        .map(|&v| f64::from(v).powi(2))
        .sum::<f64>()
        .sqrt();
    if !norm.is_finite() || norm == 0.0 {
        return None;
    }
    for v in &mut values {
        *v = (f64::from(*v) / norm) as f32;
    }
    Some(values)
}
