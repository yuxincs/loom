//! These offsets count Unicode scalar values in the Markdown alone. Chunk
//! offsets also include a title prefix.
use anyhow::{ensure, Context, Result};
use serde::{Deserialize, Deserializer, Serialize};

#[derive(Deserialize, Serialize)]
pub(super) struct PageRange {
    pub(super) page: u32,
    pub(super) start: usize,
    pub(super) end: usize,
}

// Return the gap actually inserted, in the same units as the page offsets.
// Blank sheets get a range but add neither text nor a separator.
fn append_text(markdown: &mut String, text: &str, separator: &str) -> usize {
    let gap = if markdown.is_empty() || text.is_empty() {
        ""
    } else {
        separator
    };
    markdown.push_str(gap);
    markdown.push_str(text);
    gap.chars().count()
}

pub(super) fn push_page(
    markdown: &mut String,
    ranges: &mut Vec<PageRange>,
    text: &str,
    separator: &str,
) {
    let text = text.trim();
    let gap = append_text(markdown, text, separator);
    let start = ranges.last().map_or(0, |range| range.end) + gap;
    ranges.push(PageRange {
        page: ranges.len() as u32 + 1,
        start,
        end: start + text.chars().count(),
    });
}

// A missing field means an older AI supplied no mapping. A present field
// must be an array covering every page, including pages without text.
#[derive(Default)]
pub(crate) struct PageRanges(pub(super) Option<Vec<PageRange>>);

impl<'de> Deserialize<'de> for PageRanges {
    fn deserialize<D: Deserializer<'de>>(de: D) -> Result<Self, D::Error> {
        Vec::deserialize(de).map(|ranges| Self(Some(ranges)))
    }
}

impl PageRanges {
    /// Select existing physical pages, preserving the separators between
    /// neighbours (a Markdown table can continue across a page boundary).
    /// Without a trustworthy mapping, only whole-document concatenation is safe.
    pub fn select(
        raw: Option<&str>,
        text: &str,
        count: u32,
        order: Option<&[u32]>,
    ) -> Result<(String, Self)> {
        let mut pages = Vec::new();
        if let Some(raw) = raw.filter(|s| s.trim() != "[]") {
            let ranges: Self = serde_json::from_str(raw)?;
            ranges.validate(text, count)?;
            if order.is_none() {
                return Ok((text.to_owned(), ranges));
            }
            // Convert scalar offsets to byte slices in a single forward pass.
            let mut chars = text.chars();
            let mut take = |n: usize| {
                let before = chars.as_str();
                if n > 0 {
                    chars.nth(n - 1);
                }
                &before[..before.len() - chars.as_str().len()]
            };
            let mut end = 0;
            for span in ranges.0.context("Missing page ranges")? {
                let gap = take(span.start - end);
                pages.push((gap, take(span.end - span.start)));
                end = span.end;
            }
        } else if count == 1 {
            pages.push(("", text));
        } else {
            // Legacy MiniCPM omitted a marker at some batch joins. Never
            // infer those missing boundaries from paragraph breaks.
            let (mut start, mut offset) = (0, 0);
            for line in text.split_inclusive('\n') {
                if line.trim_end_matches([' ', '\t', '\r', '\n']) == "<!-- page-break -->" {
                    pages.push(("\n\n", &text[start..offset]));
                    start = offset + line.len();
                }
                offset += line.len();
            }
            pages.push(("\n\n", &text[start..]));
            if pages.len() != count as usize {
                return Ok((text.to_owned(), Self::default()));
            }
        }
        let mut output = String::new();
        let mut ranges = Vec::new();
        let mut previous = 0;
        for i in 0..order.map_or(pages.len(), <[_]>::len) {
            let original = order.map_or(i + 1, |indices| indices[i] as usize);
            let (gap, body) = pages[original - 1];
            let separator = if previous + 1 == original && !gap.is_empty() {
                gap
            } else {
                "\n\n"
            };
            push_page(&mut output, &mut ranges, body, separator);
            previous = original;
        }
        Ok((output, Self(Some(ranges))))
    }

    pub fn validate(&self, text: &str, pages: u32) -> Result<()> {
        let Some(ranges) = &self.0 else {
            return Ok(());
        };
        ensure!(
            pages > 0 && ranges.len() == pages as usize,
            "Incorrect OCR page count"
        );
        ensure!(text.trim() == text, "Untrimmed OCR page text");
        let mut chars = text.chars();
        let mut end = 0;
        for (index, range) in ranges.iter().enumerate() {
            ensure!(
                range.page as usize == index + 1 && end <= range.start && range.start <= range.end,
                "Invalid OCR page order"
            );
            for _ in end..range.start {
                ensure!(
                    chars.next().is_some_and(char::is_whitespace),
                    "Invalid OCR page separator"
                );
            }
            let len = range.end - range.start;
            ensure!(
                len == 0 || chars.nth(len - 1).is_some(),
                "OCR page exceeds text"
            );
            end = range.end;
        }
        ensure!(chars.next().is_none(), "Incomplete OCR page coverage");
        Ok(())
    }

    pub fn json(&self) -> Result<Option<String>> {
        Ok(self.0.as_ref().map(serde_json::to_string).transpose()?)
    }

    pub fn restore(raw: Option<String>, text: &str, pages: u32) -> Result<Self> {
        let Some(raw) = raw else {
            return Ok(Self::default());
        };
        let ranges: Self = serde_json::from_str(&raw)?;
        ranges.validate(text, pages)?;
        Ok(ranges)
    }

    // Each section is validated against its own trimmed text. The last
    // end is the length of the entire transcript so far, even when the
    // preceding section ends with one or more blank pages.
    pub fn append(&mut self, markdown: &mut String, page_offset: u32, text: &str, next: Self) {
        let gap = append_text(markdown, text, "\n\n");
        if page_offset == 0 {
            *self = next;
            return;
        }
        let (Some(all), Some(mut part)) = (&mut self.0, next.0) else {
            // A partial mapping would assign subsequent text to wrong pages.
            self.0 = None;
            return;
        };
        let offset = all.last().unwrap().end + gap;
        for range in &mut part {
            range.page += page_offset;
            range.start += offset;
            range.end += offset;
        }
        all.append(&mut part);
    }
}
