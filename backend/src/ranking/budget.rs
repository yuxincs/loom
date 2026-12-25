//! Interactive search shares one deadline across retrieval and all model calls.
use std::time::Duration;

// Leave 400 ms of the two-second target for debounce, transfer and rendering.
pub const SEARCH_WORK: Duration = Duration::from_millis(1600);
// Keep time for local keyword retrieval if a query embedding stalls.
pub const KEYWORD_RESERVE: Duration = Duration::from_millis(300);
