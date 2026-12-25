//! Compose original PDF objects with MuPDF, without rasterizing PDF pages.
use super::{invalid, Action, Source};
use crate::{media::pdf_page_count, upload, App, Failure};
use anyhow::{Context, Result};
use std::{
    path::{Path, PathBuf},
    process::Stdio,
    time::Duration,
};
use tokio::process::Command;

pub(super) async fn count(path: &Path) -> Result<u32, Failure> {
    tokio::time::timeout(Duration::from_secs(15), pdf_page_count(path))
        .await
        .context("PDF inspection timed out")??
        .ok_or_else(|| invalid("Couldn’t read the PDF page count."))
}

async fn convert(cmd: &mut Command) -> Result<(), Failure> {
    let status = tokio::time::timeout(
        Duration::from_secs(120),
        cmd.env("LC_ALL", "C")
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .kill_on_drop(true)
            .status(),
    )
    .await
    .context("PDF conversion timed out")?
    .context("mutool")?;
    if !status.success() {
        return Err(invalid(
            "The original file could not be composed into a PDF.",
        ));
    }
    Ok(())
}

pub(super) async fn build(
    app: &App,
    sources: &[Source],
    action: &Action,
    pages: u32,
    pending: &mut Vec<String>,
) -> Result<(String, PathBuf), Failure> {
    let (name, path, reservation) =
        upload::reserve(app, "pdf", matches!(action, Action::Edit(_))).await?;
    pending.push(name.clone());
    drop(reservation);
    match action {
        Action::Edit(order) => {
            let selection = order
                .iter()
                .map(u32::to_string)
                .collect::<Vec<_>>()
                .join(",");
            convert(
                Command::new("mutool")
                    .args(["clean", "-gg"])
                    .arg(&sources[0].path)
                    .arg(&path)
                    .arg(selection),
            )
            .await?;
        }
        Action::Merge(..) => {
            let mut merge = Command::new("mutool");
            merge
                .args(["merge", "-o"])
                .arg(&path)
                .args(["-O", "garbage=compact"]);
            for input in sources {
                if input.mime == "application/pdf" {
                    merge.arg(&input.path);
                } else {
                    // Even the intermediate single-page PDFs are recoverable
                    // pending files. None of them becomes a document.
                    let (part, output, handle) = upload::reserve(app, "pdf", true).await?;
                    pending.push(part);
                    drop(handle);
                    convert(
                        Command::new("mutool")
                            .args(["convert", "-F", "pdf", "-o"])
                            .arg(&output)
                            .arg(&input.path)
                            .arg("1"),
                    )
                    .await?;
                    merge.arg(output);
                }
            }
            convert(&mut merge).await?;
        }
    }
    if count(&path).await? != pages {
        return Err(invalid("PDF page count does not match the selected pages."));
    }
    // A converter may replace the file instead of truncating it in place.
    let file = tokio::fs::OpenOptions::new()
        .write(true)
        .open(&path)
        .await
        .context("open composed PDF")?;
    upload::sync(&path, file).await?;
    Ok((name, path))
}
