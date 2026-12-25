//! Decode and prepare one page ahead of the remote recognizer. Keep both
//! CPU sessions warm, but allow startup before the models are installed.
use super::{deskew, layout, orientation, pages, Extraction, Page, PageCorrection};
use crate::{inference::Client, scan, weights};
use anyhow::{ensure, Context, Result};
use image::RgbImage;
use ort::session::{builder::AutoDevicePolicy, RunOptions, Session};
use std::{
    path::{Path, PathBuf},
    sync::Arc,
};
use tokio::sync::{mpsc, Mutex};

#[derive(Clone)]
pub(crate) struct Pipeline {
    dir: PathBuf,
    sessions: Arc<Mutex<Option<Sessions>>>,
}

struct Sessions {
    orientation: Session,
    layout: Session,
}

// Bound to one request only. Dropping the future closes its page queue,
// stops an active ONNX run and drops outstanding HTTP request futures.
struct Stop(Arc<RunOptions>);

impl Drop for Stop {
    fn drop(&mut self) {
        let _ = self.0.terminate();
    }
}

impl Pipeline {
    pub(crate) fn new(dir: PathBuf) -> Self {
        Self {
            dir,
            sessions: Arc::default(),
        }
    }

    pub(in crate::ocr) async fn recognize(
        &self,
        client: &Client,
        bytes: Vec<u8>,
        pdf: bool,
    ) -> Result<Extraction> {
        let mut sessions = self.sessions.clone().lock_owned().await;
        let dir = self.dir.clone();
        let options = Arc::new(RunOptions::new()?);
        let _stop = Stop(options.clone());
        let (tx, mut rx) = mpsc::channel::<Page>(1);
        let producer = tokio::task::spawn_blocking(move || {
            if sessions.is_none() {
                *sessions = Some(Sessions::load(&dir)?);
            }
            let sessions = sessions.as_mut().context("Missing OCR sessions")?;
            pages::read(bytes.into(), pdf, |number, image| {
                ensure!(!tx.is_closed(), "OCR cancelled");
                let page = sessions.prepare(number, image, &options)?;
                tx.blocking_send(page)
                    .map_err(|_| anyhow::anyhow!("OCR cancelled"))
            })
        });
        let mut output = Extraction::new(pdf);
        while let Some(page) = rx.recv().await {
            page.append(client, &mut output).await?;
        }
        // A late render or layout failure invalidates the entire transcript.
        producer.await??;
        Ok(output)
    }
}

impl Sessions {
    fn load(dir: &Path) -> Result<Self> {
        let environment = ort::init().build()?;
        let load = |path: PathBuf, threads: usize| -> ort::Result<Session> {
            Session::builder(&environment)?
                .with_auto_device(AutoDevicePolicy::PreferCPU)?
                .with_intra_threads(threads)?
                .with_inter_threads(1)?
                .with_intra_op_spinning(false)?
                .commit_from_file(path)
        };
        Ok(Self {
            orientation: load(weights::verified(dir, "orientation.onnx")?, 2)?,
            layout: load(weights::verified(dir, "layout-v4.onnx")?, 3)?,
        })
    }

    fn prepare(&mut self, number: usize, image: RgbImage, options: &RunOptions) -> Result<Page> {
        let number = number.try_into()?;
        let (clockwise, confidence) = orientation::classify(&mut self.orientation, &image, options)
            .context("Orientation classification")?;
        let image = scan::rotate(image, clockwise, 0.0);
        let deskew = deskew::estimate(&image);
        let image = scan::rotate(image, 0, deskew);
        let correction = (clockwise != 0 || deskew != 0.0).then_some(PageCorrection {
            page: number,
            clockwise,
            confidence,
            deskew,
        });
        let regions =
            layout::detect(&mut self.layout, &image, options).context("Layout detection")?;
        Ok(Page {
            number,
            image,
            regions,
            correction,
        })
    }
}
