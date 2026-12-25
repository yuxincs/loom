//! MiniCPM emits one cell token per position. Preserve pipe Markdown for
//! simple grids and use an HTML table for spans that Markdown cannot encode.

fn row(line: &str) -> Option<Vec<&str>> {
    let mut cells = Vec::new();
    let mut start = 0;
    for (end, _) in line.match_indices('<').skip(1) {
        if matches!(
            line.get(end..end + 6),
            Some("<fcel>" | "<ecel>" | "<lcel>" | "<ucel>" | "<xcel>")
        ) {
            cells.push(line[start..end].trim());
            start = end;
        }
    }
    cells.push(line[start..].trim());
    line.starts_with('<').then_some(cells)
}

fn value(cell: &str) -> Option<String> {
    let text = if cell == "<ecel>" {
        ""
    } else {
        cell.strip_prefix("<fcel>")?.trim()
    };
    Some(
        text.replace(['\r', '\n'], " ")
            .replace('&', "&amp;")
            .replace('<', "&lt;")
            .replace('>', "&gt;"),
    )
}

pub(super) fn table(raw: &str) -> Option<String> {
    let data = raw.strip_prefix("<otsl>")?.strip_suffix("</otsl>")?.trim();
    let data = data.strip_suffix("<nl>").unwrap_or(data);
    let rows = data
        .split("<nl>")
        .map(|s| row(s.trim()))
        .collect::<Option<Vec<_>>>()?;
    let width = rows.first()?.len();
    if rows.iter().any(|r| r.len() != width) {
        return None;
    }
    if rows
        .iter()
        .flatten()
        .any(|&c| matches!(c, "<lcel>" | "<ucel>" | "<xcel>"))
    {
        return spans(rows, width);
    }
    let mut lines = Vec::new();
    for (i, row) in rows.into_iter().enumerate() {
        let values = row
            .into_iter()
            .map(|c| Some(value(c)?.replace('|', r"\|")))
            .collect::<Option<Vec<_>>>()?;
        lines.push(format!("| {} |", values.join(" | ")));
        if i == 0 {
            lines.push(format!("| {} |", vec!["---"; width].join(" | ")));
        }
    }
    Some(lines.join("\n"))
}

fn spans(mut rows: Vec<Vec<&str>>, width: usize) -> Option<String> {
    let mut html = String::from("<table>\n");
    for y in 0..rows.len() {
        html.push_str("<tr>");
        for x in 0..width {
            let cell = rows[y][x];
            if cell.is_empty() {
                continue; // Already covered by a previous cell.
            }
            let content = value(cell)?;
            let right = x
                + 1
                + rows[y][x + 1..]
                    .iter()
                    .take_while(|&&c| c == "<lcel>")
                    .count();
            let bottom = y
                + 1
                + rows[y + 1..]
                    .iter()
                    .take_while(|r| r[x] == "<ucel>")
                    .count();
            // Each extension must form one rectangle. A dangling marker
            // or overlapping cell makes the caller retry this region as text.
            for r in &mut rows[y + 1..bottom] {
                if r[x + 1..right].iter().any(|&c| c != "<xcel>") {
                    return None;
                }
                r[x..right].fill("");
            }
            rows[y][x + 1..right].fill("");
            html.push_str("<td");
            if right > x + 1 {
                html.push_str(&format!(" colspan=\"{}\"", right - x));
            }
            if bottom > y + 1 {
                html.push_str(&format!(" rowspan=\"{}\"", bottom - y));
            }
            html.push('>');
            html.push_str(&content);
            html.push_str("</td>");
        }
        html.push_str("</tr>\n");
    }
    html.push_str("</table>");
    Some(html)
}
