//! Identify table blocks without rendering or altering the source Markdown.
//! Row offsets count Unicode characters from the start of the table.
pub(super) struct Table {
    pub(super) end: usize, // exclusive line index
    pub(super) header: String,
    pub(super) rows: Vec<(usize, usize)>,
}

pub(super) fn parse(lines: &[&str], start: usize) -> Option<Table> {
    let first = *lines.get(start)?;
    if opens_table(first) {
        return html(lines, start);
    }
    let divider = *lines.get(start + 1)?;
    if !divider.contains('|') || !divider.contains('-') {
        return None;
    }
    let columns = pipes(divider)?;
    let header = pipes(first)?;
    if columns.len() != header.len()
        || !columns.iter().all(|c| {
            let c = c.strip_prefix(':').unwrap_or(c);
            let c = c.strip_suffix(':').unwrap_or(c);
            !c.is_empty() && c.bytes().all(|b| b == b'-')
        })
    {
        return None;
    }
    let mut offset = first.chars().count() + divider.chars().count();
    let mut rows = Vec::new();
    for line in &lines[start + 2..] {
        let text = line.trim_start();
        let hashes = text.trim_start_matches('#');
        if (text.len() != hashes.len() && hashes.starts_with(char::is_whitespace))
            || text.starts_with('>')
            || text.starts_with("- ")
            || text.starts_with("+ ")
            || text.starts_with("* ")
            || text.starts_with("~~~")
            || text.starts_with("```")
            || pipes(line).is_none()
        {
            break;
        }
        let end = offset + line.chars().count();
        rows.push((offset, end));
        offset = end;
    }
    Some(Table {
        end: start + 2 + rows.len(),
        header: header
            .into_iter()
            .map(|s| s.trim_matches(['*', '`']).replace(r"\|", "|"))
            .collect::<Vec<_>>()
            .join(" | "),
        rows,
    })
}

// Split on unescaped pipes. A leading and trailing pipe are optional.
fn pipes(line: &str) -> Option<Vec<&str>> {
    let mut escaped = false;
    let mut cells = line
        .trim()
        .split(|c| {
            let boundary = c == '|' && !escaped;
            escaped = c == '\\' && !escaped;
            boundary
        })
        .map(str::trim)
        .collect::<Vec<_>>();
    if cells.len() < 2 {
        return None;
    }
    if cells.last() == Some(&"") {
        cells.pop();
    }
    if cells.first() == Some(&"") {
        cells.remove(0);
    }
    (!cells.is_empty()).then_some(cells)
}

fn opens_table(line: &str) -> bool {
    line.trim_start()
        .split(['>', ' ', '\t', '\n', '\r'])
        .next()
        .is_some_and(|tag| tag.eq_ignore_ascii_case("<table"))
}

// The OCR engine emits HTML inside Markdown. Only consume a complete block,
// so a missing closing tag cannot eat the rest of a document.
fn html(lines: &[&str], start: usize) -> Option<Table> {
    let last = lines[start..]
        .iter()
        .enumerate()
        .take_while(|(i, line)| *i == 0 || !opens_table(line))
        .find(|(_, line)| {
            line.trim_end()
                .strip_suffix('>')
                .and_then(|s| s.rsplit_once('<'))
                .is_some_and(|(_, tag)| tag.trim_end().eq_ignore_ascii_case("/table"))
        })?
        .0;
    let end = start + last + 1;
    let source = lines[start..end].concat();
    let mut rows = Vec::new();
    let mut heads = Vec::new();
    let mut in_head = false;
    let mut row = None;
    let mut inferred = String::new();
    let (mut byte, mut offset) = (0, 0);
    for (a, tag, b) in tags(&source) {
        match tag.to_ascii_lowercase().as_str() {
            "thead" => in_head = true,
            "/thead" => in_head = false,
            "tr" => row = Some(a),
            "/tr" => {
                let Some(begin) = row.take() else { continue };
                if rows.is_empty() {
                    let (columns, all_th) = labels(&source[begin..b]);
                    let text = columns.join(" | ");
                    if in_head || all_th {
                        if !text.is_empty() {
                            heads.push(text);
                        }
                        continue;
                    }
                    // OCR uses td even for labels. Keep this candidate as a data
                    // row and repeat it only if it looks like short column names.
                    if heads.is_empty()
                        && text.chars().count() <= 256
                        && !text.contains(char::is_numeric)
                        && columns.iter().all(|c| c.chars().count() <= 64)
                        && columns
                            .iter()
                            .filter(|c| c.contains(char::is_alphabetic))
                            .count()
                            >= 2
                    {
                        inferred = text;
                    }
                }
                let from = offset + source[byte..begin].chars().count();
                offset = from + source[begin..b].chars().count();
                byte = b;
                rows.push((from, offset));
            }
            _ => {}
        }
    }
    if rows.len() > 1 && !inferred.is_empty() {
        heads.push(inferred);
    }
    Some(Table {
        end,
        header: heads.join("\n"),
        rows,
    })
}

// Retain byte bounds for slicing, even when rows span lines or share a line.
fn tags(source: &str) -> impl Iterator<Item = (usize, &str, usize)> {
    let mut pos = 0;
    std::iter::from_fn(move || {
        let mut a = pos + source[pos..].find('<')?;
        let mut b = a + 1;
        let mut quote = None;
        // Values can contain '<' in OCR text or '>' in quoted attributes.
        loop {
            let c = *source.as_bytes().get(b)?;
            match (quote, c) {
                (Some(q), _) if c == q => quote = None,
                (None, b'\'' | b'"') => quote = Some(c),
                (None, b'<') => a = b,
                (None, b'>') => break,
                _ => {}
            }
            b += 1;
        }
        let name = source[a + 1..b]
            .split_ascii_whitespace()
            .next()
            .unwrap_or("");
        pos = b + 1;
        Some((a, name, pos))
    })
}

fn labels(row: &str) -> (Vec<String>, bool) {
    let mut columns = Vec::new();
    let mut cell = String::new();
    let mut all_th = true;
    let mut text_start = None;
    for (a, tag, b) in tags(row) {
        if let Some(i) = text_start {
            cell.push_str(&row[i..a]);
            cell.push(' ');
            text_start = Some(b);
        }
        match tag.to_ascii_lowercase().as_str() {
            "th" | "td" => {
                text_start = Some(b);
                all_th &= tag.eq_ignore_ascii_case("th");
            }
            "/th" | "/td" => {
                let label = cell
                    .replace("&nbsp;", " ")
                    .replace("&amp;", "&")
                    .split_whitespace()
                    .collect::<Vec<_>>()
                    .join(" ");
                if !label.is_empty() {
                    columns.push(label);
                }
                cell.clear();
                text_start = None;
            }
            _ => {}
        }
    }
    let explicit = all_th && !columns.is_empty();
    (columns, explicit)
}
