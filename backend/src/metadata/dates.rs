//! Classify printed date evidence for passage selection without guessing a calendar date.
use regex::Regex;
use std::sync::LazyLock;

// Detect a printed date, including ambiguous numeric conventions.
// Never resolve it here. The model still sees the original spelling and label.
static DATE: LazyLock<Regex> = LazyLock::new(|| {
    let month = concat!(
        r"(?:jan(?:uary|vier|uar)?|ene(?:ro)?|feb(?:ruary|rero|ruar)?|f[ée]vr(?:ier)?|",
        r"mar(?:ch|s|zo)?|m[äa]rz|apr(?:il)?|avr(?:il)?|abr(?:il)?|",
        r"may(?:o)?|mai|jun(?:e|io|i)?|juin|jul(?:y|io|i)?|juil(?:let)?|",
        r"aug(?:ust)?|ao[uû]t|ago(?:sto)?|sep(?:t(?:ember|embre|iembre)?)?|",
        r"o[ck]t(?:ober|obre|ubre)?|nov(?:ember|embre|iembre)?|",
        r"de[cz](?:ember)?|déc(?:embre)?|dic(?:iembre)?)\.?",
    );
    let year = r"(?:19|20)[0-9]{2}";
    let sep = r"\s*[-./]\s*";
    let join = r"(?:[\s,.-]+(?:de\s+)?)";
    Regex::new(&format!(
        r"(?ix)
          {year}\s*年\s*[0-9]{{1,2}}\s*月\s*[0-9]{{1,2}}\s*[日号]?
        | {year}{sep}[0-9]{{1,2}}{sep}[0-9]{{1,2}}
        | [0-9]{{1,2}}{sep}[0-9]{{1,2}}{sep}(?:{year}|[0-9]{{2}})
        | [0-9]{{1,2}}(?:st|nd|rd|th|er)?{join}{month}{join}{year}
        | {month}{join}[0-9]{{1,2}}(?:st|nd|rd|th)?{join}{year}"
    ))
    .unwrap()
});

static ISSUE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(concat!(
        r"(?ix)\b(issu(?:ed|e|ance)|",
        r"(?:statement|invoice|receipt|bill|purchase|transaction|sale)\s+date|",
        r"date\s+of\s+(?:sale|purchase|transaction)|purchased|billed|",
        r"paid\s+on|dated|",
        r"emisi[oó]n|expedici[oó]n|emitid[ao]|compra|",
        r"[ée]mis(?:e|sion)?|facturation|achat|",
        r"ausgestellt|ausstellung(?:sdatum)?|rechnungsdatum|",
        r"belegdatum|kaufdatum)\b|",
        r"開票|开票|出具|签发|交易日|購買日|購入日|領収日|発行|發行",
    ))
    .unwrap()
});

static OTHER: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(concat!(
        r"(?ix)\b(due|deadline|pay\s+by|expir\w*|deliver\w*|shipp\w*|",
        r"dispatch\w*|service|coverage|period|valid\w*|effective|",
        r"event|printed|print|generated|appointment|previous|revision|inspection|",
        r"posting|posted|activity|scheduled|",
        r"vencimiento|entrega|impresi[oó]n|",
        r"[ée]ch[ée]ance|livraison|impression|",
        r"f[äa]llig\w*|zahlbar|liefer\w*|druck\w*)\b|",
        r"到期|截止|付款期限|有效|期日|印刷|打印|配送|利用日|締切",
    ))
    .unwrap()
});

// MiniCPM also emits HTML tables, sometimes on one line. Locate the same
// column in the closest header row without changing the source text.
fn html_column(before: &str) -> Option<&str> {
    static ROW: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"(?i)<tr\b[^>]*>").unwrap());
    static CELL: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"(?i)<td\b[^>]*>").unwrap());
    static HEADER: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"(?is)<th\b[^>]*>(.*?)</th>").unwrap());
    if !before.contains('<') {
        return None;
    }
    let table = before.rsplit("</table>").next()?;
    let last = ROW.find_iter(table).last()?;
    let row = &table[last.end()..];
    let cell = CELL.find_iter(row).last()?;
    if row[cell.end()..].contains("</td>") {
        return None;
    }
    let col = CELL.find_iter(&row[..cell.start()]).count();
    let cells = ROW
        .split(&table[..last.start()])
        .filter(|line| HEADER.is_match(line))
        .last()?;
    Some(HEADER.captures_iter(cells).nth(col)?.get(1)?.as_str())
}

// Use the date's own table column. A row with both a due date and an issue
// date must not lend the stronger label to both cells.
fn label(text: &str, start: usize) -> &str {
    // Bound the lookback even for a single-line CSV or HTML table with
    // thousands of dates. Re-scanning the entire line per match is quadratic.
    let before = &text[text.ceil_char_boundary(start.saturating_sub(4096))..start];
    let (prior, row) = before.rsplit_once('\n').unwrap_or(("", before));
    if let Some(column) = html_column(before) {
        return column;
    }
    if row.contains('|') {
        let col = row.matches('|').count();
        let mut lines = prior.lines().rev().take(24).take_while(|s| s.contains('|'));
        while let Some(line) = lines.next() {
            if line.contains("---") && line.chars().all(|c| "|-: \t".contains(c)) {
                if let Some(cell) = lines.next().and_then(|h| h.split('|').nth(col)) {
                    return cell;
                }
            }
        }
    }
    let recent = &before[before.ceil_char_boundary(before.len().saturating_sub(128))..];
    if row.trim_matches(|c: char| !c.is_alphanumeric()).is_empty() {
        recent
            .lines()
            .rev()
            .find(|s| s.chars().any(char::is_alphanumeric))
            .unwrap_or("")
    } else {
        &row[row.ceil_char_boundary(row.len().saturating_sub(128))..]
    }
}

pub(crate) fn dates(text: &str) -> impl Iterator<Item = regex::Match<'_>> {
    DATE.find_iter(text).filter(move |m| {
        !text[..m.start()].ends_with(|c: char| c.is_ascii_digit())
            && !text[m.end()..].starts_with(|c: char| c.is_ascii_digit())
    })
}

pub(crate) fn priority(text: &str, start: usize) -> i8 {
    let cue = label(text, start);
    let positive = ISSUE.find_iter(cue).last().map(|m| m.end());
    let negative = OTHER.find_iter(cue).last().map(|m| m.end());
    match positive.cmp(&negative) {
        std::cmp::Ordering::Greater => 2,
        std::cmp::Ordering::Equal => 1,
        std::cmp::Ordering::Less => 0,
    }
}
