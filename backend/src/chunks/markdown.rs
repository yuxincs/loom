//! Preserve source spans for search. Only the embedding input receives a prefix.
use super::{tables, LIMIT, OVERLAP};
use pulldown_cmark::{Event, Options, Parser, Tag};
use std::ops::Range;

#[derive(Debug)]
pub(super) struct Passage {
    pub span: Range<usize>,
    pub context: String,
}

#[derive(Clone, Copy)]
enum Kind {
    Text,
    Heading(usize),
    Code,
    Container,
}

#[derive(Clone, Copy)]
struct Marker {
    kind: Kind,
    end: usize,
}

// Translate CommonMark byte offsets to line boundaries once. Keep nested markers
// so an oversized list or quote can fall back to its constituent blocks.
fn markers(body: &str, lines: &[&str]) -> Vec<Option<Marker>> {
    let mut bytes = vec![0];
    for line in lines {
        bytes.push(bytes.last().unwrap() + line.len());
    }
    let mut result = vec![None; lines.len()];
    for (event, range) in Parser::new_ext(body, Options::ENABLE_TABLES).into_offset_iter() {
        let kind = match event {
            Event::Start(Tag::Heading { level, .. }) => Kind::Heading(level as usize),
            Event::Start(Tag::CodeBlock(_)) => Kind::Code,
            Event::Start(Tag::BlockQuote(_) | Tag::List(_) | Tag::Item) => Kind::Container,
            Event::Start(Tag::Paragraph | Tag::HtmlBlock | Tag::Table(_)) | Event::Rule => {
                Kind::Text
            }
            _ => continue,
        };
        let first = bytes.partition_point(|&b| b <= range.start) - 1;
        let end = bytes.partition_point(|&b| b < range.end);
        if first < end {
            result[first].get_or_insert(Marker { kind, end });
        }
    }
    result
}

#[derive(Clone, Copy, PartialEq)]
enum Flow {
    Pack,
    KeepNext, // a heading or a table header
    TableEnd, // no column context on unrelated prose
}

struct Block {
    span: Range<usize>,
    prefix: String,
    flow: Flow,
}

fn trim(chars: &[char], mut span: Range<usize>) -> Range<usize> {
    while span.start < span.end && chars[span.end - 1].is_whitespace() {
        span.end -= 1;
    }
    while span.start < span.end && chars[span.start].is_whitespace() {
        span.start += 1;
    }
    span
}

// The most specific heading and the column labels are the most useful context.
// Prefer the intact source block when the two compete for the same budget.
fn prefix(headings: &[String], header: &str) -> String {
    let mut result = String::new();
    for h in headings.iter().rev().filter(|h| !h.is_empty()) {
        if result.chars().count() + h.chars().count() + 1 > 160 {
            break;
        }
        result.insert_str(0, &format!("{h}\n"));
    }
    if !header.is_empty() {
        result.extend(header.chars().take(300));
        result.push('\n');
    }
    result
}

// Group all of a section's blocks if they fit. Nested sections are
// collapsed first so they remain whole even inside a very long parent.
fn close_sections(blocks: &mut Vec<Block>, stack: &mut Vec<(usize, usize)>, level: usize) {
    while stack.last().is_some_and(|&(rank, _)| rank >= level) {
        let (_, first) = stack.pop().unwrap();
        let end = blocks.last().unwrap().span.end;
        if end - blocks[first].span.start <= LIMIT {
            blocks.truncate(first + 1);
            blocks[first].span.end = end;
            blocks[first].flow = Flow::Pack;
        }
    }
}

fn append_table(
    blocks: &mut Vec<Block>,
    chars: &[char],
    range: Range<usize>,
    headings: &[String],
    table: &tables::Table,
) {
    let span = trim(chars, range.clone());
    if span.len() <= LIMIT || table.rows.is_empty() {
        blocks.push(Block {
            span,
            prefix: prefix(headings, ""),
            flow: Flow::Pack,
        });
        return;
    }
    // Keep the wrapper and header in the source. Only later passages
    // need an extra copy of the column labels in their embedding input.
    let mut at = range.start;
    for &(a, b) in &table.rows {
        let before = trim(chars, at..range.start + a);
        if !before.is_empty() {
            blocks.push(Block {
                span: before,
                prefix: prefix(headings, ""),
                flow: Flow::KeepNext,
            });
        }
        let row = trim(chars, range.start + a..range.start + b);
        blocks.push(Block {
            span: row,
            prefix: prefix(headings, &table.header),
            flow: Flow::Pack,
        });
        at = range.start + b;
    }
    let tail = trim(chars, at..range.end);
    if !tail.is_empty() {
        let last = blocks.last_mut().unwrap();
        if last.span.len() > LIMIT || tail.end - last.span.start <= LIMIT {
            last.span.end = tail.end;
        } else {
            blocks.push(Block {
                span: tail,
                prefix: String::new(),
                flow: Flow::Pack,
            });
        }
    }
    blocks.last_mut().unwrap().flow = Flow::TableEnd;
}

fn blocks(title_chars: usize, body: &str, chars: &[char]) -> Vec<Block> {
    let mut blocks = Vec::new();
    if title_chars > 0 {
        blocks.push(Block {
            span: 0..title_chars,
            prefix: String::new(),
            flow: Flow::KeepNext,
        });
    }
    let lines: Vec<_> = body.split_inclusive('\n').collect();
    let marks = markers(body, &lines);
    let mut offsets = vec![title_chars + 1];
    for line in &lines {
        offsets.push(offsets.last().unwrap() + line.chars().count());
    }
    let mut headings = vec![String::new(); 6];
    let mut sections = Vec::new();
    let mut i = 0;
    while i < lines.len() {
        if lines[i].trim().is_empty() {
            i += 1;
            continue;
        }
        let start = offsets[i];
        let Marker { kind, end } = marks[i].unwrap_or(Marker {
            kind: Kind::Text,
            end: i + 1,
        });
        let mut flow = Flow::Pack;
        let mut j = end;
        match kind {
            Kind::Heading(level) => {
                close_sections(&mut blocks, &mut sections, level);
                sections.push((level, blocks.len()));
                headings[level - 1..].fill(String::new());
                flow = Flow::KeepNext;
            }
            Kind::Code => {}
            Kind::Container if offsets[end] - start <= LIMIT => {}
            _ => {
                if let Some(table) = tables::parse(&lines, i) {
                    append_table(
                        &mut blocks,
                        chars,
                        start..offsets[table.end],
                        &headings,
                        &table,
                    );
                    i = table.end;
                    continue;
                }
                // OCR may place tables directly against prose without a blank
                // line. A parser's HTML/paragraph range can absorb the next table.
                j = i + 1;
                while j < lines.len()
                    && !lines[j].trim().is_empty()
                    && marks[j].is_none()
                    && tables::parse(&lines, j).is_none()
                {
                    j += 1;
                }
            }
        }
        let mut span = trim(chars, start..offsets[j]);
        // Preserve indented code and list markers whenever the indentation fits.
        if matches!(kind, Kind::Code | Kind::Container) && span.end - start <= LIMIT {
            span.start = start;
        }
        blocks.push(Block {
            span,
            prefix: prefix(&headings, ""),
            flow,
        });
        if let Kind::Heading(level) = kind {
            headings[level - 1] = lines[i]
                .trim()
                .trim_matches('#')
                .trim()
                .chars()
                .take(120)
                .collect();
        }
        i = j;
    }
    close_sections(&mut blocks, &mut sections, 1);
    blocks
}

// Only oversized indivisible blocks need a sliding window. Prefer a full line,
// then a sentence, then a word, then a Unicode character as a last resort.
fn boundary(chars: &[char], start: usize, stop: usize) -> usize {
    let range = start + (stop - start) * 2 / 3..=stop;
    for level in 0..3 {
        if let Some(end) = range.clone().rev().find(|&i| match level {
            0 => chars[i - 1] == '\n',
            1 => {
                matches!(chars[i - 1], '。' | '！' | '？')
                    || (matches!(chars[i - 1], '.' | '!' | '?') && chars[i].is_whitespace())
            }
            _ => chars[i - 1].is_whitespace(),
        }) {
            return end;
        }
    }
    stop
}

fn fit_prefix(prefix: &str, available: usize) -> String {
    let mut size = 0;
    let mut kept = "";
    for line in prefix.split_inclusive('\n').rev() {
        size += line.chars().count();
        if size > available {
            break;
        }
        kept = &prefix[prefix.len() - kept.len() - line.len()..];
    }
    kept.to_owned()
}

pub(super) fn passages(title: &str, body: &str, chars: &[char]) -> Vec<Passage> {
    if chars.len() <= LIMIT {
        return vec![Passage {
            span: 0..chars.len(),
            context: String::new(),
        }];
    }
    let blocks = blocks(title.chars().count(), body, chars);
    let mut out = Vec::new();
    let mut i = 0;
    while i < blocks.len() {
        let first = &blocks[i];
        let mut start = first.span.start;
        // If a section starts with a huge paragraph or row, include the short
        // heading(s) in its first window. Continue with the full heading path.
        let mut body = i;
        while blocks[body].flow == Flow::KeepNext
            && body + 1 < blocks.len()
            && blocks[body + 1].span.start - start <= LIMIT / 3
        {
            body += 1;
        }
        if blocks[body].span.len() > LIMIT {
            let end = blocks[body].span.end;
            let mut context = first.prefix.clone();
            while end - start + context.chars().count() > LIMIT {
                let stop = boundary(chars, start, start + LIMIT - context.chars().count());
                out.push(Passage {
                    span: start..stop,
                    context,
                });
                context = blocks[body].prefix.clone();
                start = stop - OVERLAP;
                if let Some(k) =
                    (start..start + OVERLAP / 2).find(|&k| chars[k - 1].is_whitespace())
                {
                    start = k;
                }
            }
            out.push(Passage {
                span: start..end,
                context,
            });
            i = body + 1;
            continue;
        }

        let mut end = first.span.end;
        if blocks[body].span.end - start <= LIMIT {
            end = blocks[body].span.end;
            i = body;
        }
        let context = fit_prefix(&first.prefix, LIMIT - (end - start));
        let budget = LIMIT - context.chars().count();
        i += 1;
        while let Some(next) = blocks.get(i) {
            if blocks[i - 1].flow == Flow::TableEnd || next.span.end - start > budget {
                break;
            }
            if next.flow == Flow::KeepNext
                && blocks
                    .get(i + 1)
                    .is_some_and(|b| b.span.end - start > budget)
            {
                break;
            }
            end = next.span.end;
            i += 1;
        }
        out.push(Passage {
            span: start..end,
            context,
        });
    }
    out
}
