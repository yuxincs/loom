//! Read originals in place. Only the current OCR request needs to fit in RAM.
use crate::media::{parse_page_count, scan_mime, PNG};
use anyhow::{bail, ensure, Context, Result};
use sha2::{Digest, Sha256};
use std::{path::Path, process::Stdio, time::Duration};
use tokio::{fs::File, io::AsyncReadExt, process::Command};

const LIMIT: usize = 32 * 1024 * 1024;

pub enum Source {
    Csv(String),
    Image(Vec<u8>),
    Pdf { pages: u32, digest: Vec<u8> },
}

pub async fn digest(path: &Path) -> Result<Vec<u8>> {
    let mut file = File::open(path).await?;
    let mut hash = Sha256::new();
    let mut buf = vec![0; 128 * 1024];
    loop {
        let n = file.read(&mut buf).await?;
        if n == 0 {
            return Ok(hash.finalize().to_vec());
        }
        hash.update(&buf[..n]);
    }
}

async fn payload(path: &Path) -> Result<Option<Vec<u8>>> {
    let file = File::open(path).await?;
    let size = file.metadata().await?.len();
    if size > LIMIT as u64 {
        return Ok(None);
    }
    let mut bytes = Vec::with_capacity(size as usize);
    file.take(LIMIT as u64 + 1).read_to_end(&mut bytes).await?;
    Ok((bytes.len() <= LIMIT).then_some(bytes))
}

fn scratch() -> Result<tempfile::TempDir> {
    let mut builder = tempfile::Builder::new();
    builder.prefix("loom-refresh-");
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        builder.permissions(std::fs::Permissions::from_mode(0o700));
    }
    Ok(builder.tempdir()?)
}

// Keep converter output private. Dropping the future kills the child before
// its private scratch directory is removed.
async fn run(cmd: &mut Command, stdout: Stdio) -> Result<Vec<u8>> {
    let child = cmd
        .env("LC_ALL", "C")
        .stdin(Stdio::null())
        .stdout(stdout)
        .stderr(Stdio::null())
        .kill_on_drop(true)
        .spawn()?;
    let output = tokio::time::timeout(Duration::from_secs(120), child.wait_with_output())
        .await
        .context("document conversion timed out")??;
    ensure!(output.status.success(), "document conversion failed");
    Ok(output.stdout)
}

async fn page_count(path: &Path) -> Result<u32> {
    let info = run(
        Command::new("pdfinfo").arg(std::path::absolute(path)?),
        Stdio::piped(),
    )
    .await?;
    parse_page_count(&info).context("missing PDF page count")
}

fn csv_table(path: &Path) -> Result<String> {
    let rows = csv::ReaderBuilder::new()
        .has_headers(false)
        .flexible(true)
        .from_path(path)?
        .into_records()
        .collect::<csv::Result<Vec<_>>>()?;
    let width = rows
        .iter()
        .map(csv::StringRecord::len)
        .max()
        .context("empty CSV")?;
    let mut table = String::new();
    for (index, row) in rows.iter().enumerate() {
        if index > 0 {
            table.push('\n');
        }
        table.push('|');
        for col in 0..width {
            let field = row
                .get(col)
                .unwrap_or_default()
                .replace('\\', "\\\\")
                .replace('|', "\\|")
                .replace('&', "&amp;")
                .replace('<', "&lt;")
                .replace('>', "&gt;")
                .replace("\r\n", "\n")
                .replace('\n', "<br>");
            table.push(' ');
            table.push_str(&field);
            table.push_str(" |");
        }
        if index == 0 {
            table.push_str("\n|");
            table.push_str(&" --- |".repeat(width));
        }
    }
    Ok(table)
}

pub async fn load(path: &Path, mime: &str) -> Result<Source> {
    // Legacy imports may have incorrect MIME metadata or file extensions.
    let mut header = Vec::with_capacity(12);
    File::open(path)
        .await?
        .take(12)
        .read_to_end(&mut header)
        .await?;
    if let Some(kind) = scan_mime(&header) {
        if kind == "application/pdf" {
            let (pages, digest) = tokio::try_join!(page_count(path), digest(path))?;
            return Ok(Source::Pdf { pages, digest });
        }
        return Ok(Source::Image(
            payload(path)
                .await?
                .context("image exceeds OCR payload limit")?,
        ));
    }
    if header.get(4..8) == Some(b"ftyp") {
        let temp = scratch()?;
        let png = temp.path().join("decoded.png");
        run(
            Command::new("/usr/bin/sips")
                .args(["-s", "format", "png"])
                .arg(std::path::absolute(path)?)
                .arg("--out")
                .arg(&png),
            Stdio::null(),
        )
        .await?;
        let bytes = payload(&png)
            .await?
            .context("decoded image exceeds OCR payload limit")?;
        ensure!(bytes.starts_with(PNG), "invalid decoded image");
        return Ok(Source::Image(bytes));
    }
    if mime
        .split(';')
        .next()
        .is_some_and(|s| s.trim().eq_ignore_ascii_case("text/csv"))
    {
        let path = path.to_owned();
        return tokio::task::spawn_blocking(move || csv_table(&path).map(Source::Csv)).await?;
    }
    bail!("unsupported document format")
}

// Zero-based, half-open ranges in Core become one-based inclusive ranges in
// MuPDF. None asks the caller to split again or render a single oversized page.
pub async fn section(path: &Path, pages: u32, start: u32, end: u32) -> Result<Option<Vec<u8>>> {
    ensure!(start < end && end <= pages, "invalid PDF page range");
    if end - start > 20 {
        return Ok(None);
    }
    if start == 0 && end == pages {
        return payload(path).await;
    }
    let temp = scratch()?;
    let out = temp.path().join("section.pdf");
    run(
        Command::new("mutool")
            .args(["merge", "-o"])
            .arg(&out)
            .arg(std::path::absolute(path)?)
            .arg(format!("{}-{end}", start + 1)),
        Stdio::null(),
    )
    .await?;
    payload(&out).await
}

pub async fn raster(path: &Path, start: u32, dpi: u32) -> Result<Vec<u8>> {
    let page = start.checked_add(1).context("invalid PDF page")?;
    // Bound the long edge even for oversized sheets. Keep the same physical
    // scale limit at both resolutions (3000 pixels at 216 dpi).
    let edge = (3000 * dpi).div_ceil(216).to_string();
    let bytes = run(
        Command::new("mutool")
            .args([
                "draw",
                "-q",
                "-F",
                "png",
                "-c",
                "rgb",
                "-o",
                "-",
                "-b",
                "CropBox",
                "-r",
                &dpi.to_string(),
                "-w",
                &edge,
                "-h",
                &edge,
            ])
            .arg(std::path::absolute(path)?)
            .arg(page.to_string()),
        Stdio::piped(),
    )
    .await?;
    ensure!(
        bytes.starts_with(PNG) && bytes.len() <= LIMIT,
        "invalid rasterized page"
    );
    Ok(bytes)
}
