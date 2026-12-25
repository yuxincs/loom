//! Choose source passages before indexing, without embedding the document twice.
use super::dates;
use regex::Regex;
use std::{borrow::Cow, cmp::Reverse, collections::HashMap, ops::Range, sync::LazyLock};

const BUDGET: usize = 12_000;
const SHORT: usize = 4_096;
const PASSAGE: usize = 768;
const GAP: &str = "\n\n[…]\n\n";

static IDENTITY: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(concat!(
        r"(?ix)\b(subject|issuer|issued\s+by|from|title|purpose|regarding|",
        r"objet|émetteur|asunto|emisor|betreff|aussteller)\s*[:：\-]|\b(",
        r"invoice|receipt|statement|notice|agreement|certificate|report|renewal|",
        r"facture|relevé|attestation|factura|recibo|rechnung|bescheid|quittung)\b|",
        r"件名|主旨|主题|標題|标题|請求書|領収書|通知書|发票|發票|收据|收據|对账单",
    ))
    .unwrap()
});

// Keep neighboring lines (including table headers) together. Bound even a
// single OCR line with no spaces without cutting through a UTF-8 character.
fn blocks(text: &str) -> impl Iterator<Item = (Range<usize>, i8)> + '_ {
    let mut start = 0;
    let mut printed = dates::dates(text).peekable();
    std::iter::from_fn(move || {
        let rest = &text[start..];
        if rest.is_empty() {
            return None;
        }
        let piece = &rest[..rest.floor_char_boundary(PASSAGE.min(rest.len()))];
        let paragraph = piece.match_indices("\n\n").find(|(i, _)| {
            // OCR can put a form value on its own line after a blank line.
            !piece[..*i].trim_end().ends_with([':', '：'])
        });
        let len = if let Some((i, _)) = paragraph {
            i + 2
        } else if piece.len() == rest.len() {
            piece.len()
        } else {
            piece
                .rfind('\n')
                .or_else(|| piece.rfind(' '))
                .map_or(piece.len(), |i| i + 1)
        };
        let mut span = start..start + len;
        let mut date = 0;
        while let Some(m) = printed.next_if(|m| m.start() < span.end) {
            // Keep a multi-word date together even if the cutoff falls
            // inside it. Bound pathological matches with long whitespace.
            span.end = span.end.max(
                m.end()
                    .min(text.floor_char_boundary((start + PASSAGE + 128).min(text.len()))),
            );
            if date < 2 {
                date = date.max(dates::priority(text, m.start()));
            }
        }
        start = span.end;
        Some((span, date))
    })
}

pub(crate) fn excerpt(text: &str) -> Cow<'_, str> {
    if text.len() <= SHORT {
        return Cow::Borrowed(text);
    }
    // Group page furniture, repeated legal copy and ledger rows even as
    // their page numbers, amounts and dates change. Keep the strongest copy.
    let mut unique = HashMap::new();
    for (span, date) in blocks(text) {
        let block = text[span.clone()].trim();
        if block.is_empty() || block.lines().all(|s| s.trim_start().starts_with("![")) {
            continue;
        }
        let identity = IDENTITY.is_match(block);
        // Merged statements can have identical labels and distinct periods.
        let signature = if identity || date == 2 || block.starts_with("# ") {
            block.to_lowercase()
        } else {
            block
                .chars()
                .filter(|c| c.is_alphabetic())
                .flat_map(char::to_lowercase)
                .collect()
        };
        if signature.is_empty() {
            continue;
        }
        let heading = block
            .lines()
            .map(|line| match line.trim_start() {
                s if s.starts_with("# ") => 10,
                s if s.starts_with("## ") => 7,
                s if s.starts_with("### ") => 4,
                _ => 0,
            })
            .max()
            .unwrap_or_default();
        let mut score = heading + 9 * i32::from(identity);
        score += if date == 2 { 14 } else { i32::from(date) };
        score += 3 * i32::from(span.start == 0) + i32::from(span.end == text.len());
        // Short field/value tables often identify the document. Long tables
        // and quoted text are weaker signals unless they carry a labeled date.
        let ledger = (block.starts_with('|') && block.lines().count() > 5)
            || (block.starts_with("<table") && block.matches("<tr").count() > 5);
        if ledger || block.starts_with('>') {
            score -= 3;
        }
        let (best, count) = unique
            .entry(signature)
            .or_insert(((score, span.clone()), 0));
        *count += 1;
        if score > best.0 {
            *best = (score, span);
        }
    }
    // A dense register can fit in the byte budget yet cost thousands of
    // tokens. Keep ordinary prose intact when there is no recurring template.
    if text.len() <= BUDGET && unique.values().all(|(_, count)| *count < 3) {
        return Cow::Borrowed(text);
    }
    // An issuer often appears both on the letterhead and in the signature.
    // Deduplicate that pair, but only penalize three or more occurrences.
    let mut ranked = unique
        .into_values()
        .map(|((score, span), count)| (score - (count - 2).clamp(0, 4) * 3, span))
        .collect::<Vec<_>>();
    ranked.sort_unstable_by_key(|(score, span)| (Reverse(*score), span.start));

    let mut remaining = BUDGET;
    let mut selected = Vec::new();
    for (score, span) in ranked {
        if score < 0 && !selected.is_empty() {
            break;
        }
        let cost = span.len() + GAP.len();
        if cost <= remaining {
            remaining -= cost;
            selected.push(span);
        }
    }
    if selected.is_empty() {
        return Cow::Borrowed(&text[..text.floor_char_boundary(BUDGET)]);
    }
    selected.sort_unstable_by_key(|s| s.start);
    let mut out = String::new();
    let mut previous = None;
    for span in selected {
        if previous.is_some_and(|end| end != span.start) {
            out.push_str(GAP);
        }
        out.push_str(&text[span.clone()]);
        previous = Some(span.end);
    }
    Cow::Owned(out)
}
