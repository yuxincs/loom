//! Page preparation runs locally. Only the regions that need transcription
//! cross the inference boundary. Completed regions are assembled in reading
//! order, regardless of the order in which the model returns them.
#[cfg(not(feature = "test-fixtures"))]
mod deskew;
mod layout;
#[cfg(not(feature = "test-fixtures"))]
mod native;
#[cfg(not(feature = "test-fixtures"))]
mod orientation;
mod otsl;
#[cfg(not(feature = "test-fixtures"))]
mod pages;
mod recognition;

#[cfg(not(feature = "test-fixtures"))]
pub(crate) use native::Pipeline;

use super::{Extraction, PageCorrection};
use crate::inference::Client;
use anyhow::{ensure, Result};
use futures_util::{stream, StreamExt};
use image::RgbImage;
use std::sync::Arc;

#[derive(Clone, Copy, PartialEq, Eq)]
#[cfg_attr(
    feature = "test-fixtures",
    derive(serde::Deserialize),
    serde(rename_all = "snake_case")
)]
enum Kind {
    Text,
    Heading,
    Paragraph,
    Caption,
    Figure,
    Chart,
    Table,
    Formula,
    InlineFormula,
    Seal,
    Ignore,
}

#[derive(Clone, Copy)]
#[cfg_attr(feature = "test-fixtures", derive(serde::Deserialize))]
struct Region {
    kind: Kind,
    bbox: [u32; 4],
}

struct Page {
    number: u32,
    image: RgbImage,
    regions: Vec<Region>,
    correction: Option<PageCorrection>,
}

impl Page {
    async fn append(mut self, client: &Client, output: &mut Extraction) -> Result<()> {
        let (w, h) = self.image.dimensions();
        output.page_corrections.extend(self.correction);
        ensure!(
            self.regions.iter().all(|region| {
                let [x, y, right, bottom] = region.bbox;
                x < right && right <= w && y < bottom && bottom <= h
            }),
            "Invalid OCR region"
        );
        layout::filter_overlaps(&mut self.regions, w, h);
        // A detector can miss all the text on a sparse page. A page containing
        // only ignored headers or footers must remain blank.
        let fallback = self.regions.is_empty();
        if fallback {
            self.regions.push(Region {
                kind: Kind::Text,
                bbox: [0, 0, w, h],
            });
        }
        let image = Arc::new(self.image);
        let mut pending = stream::iter(self.regions.into_iter().enumerate())
            .filter(|(_, region)| std::future::ready(region.kind != Kind::Ignore))
            .map(|(order, region)| {
                let image = image.clone();
                async move {
                    let block = recognition::read(client, image, region, fallback).await?;
                    Ok::<_, anyhow::Error>((order, region, block))
                }
            })
            .buffered(client.concurrency());
        let mut markdown = String::new();
        while let Some(next) = pending.next().await {
            let (order, region, block) = next?;
            let text = match block {
                recognition::Block::Text(text) => text,
                recognition::Block::Figure(png) => {
                    let src = output.figure(
                        self.number,
                        order,
                        region.bbox.map(|n| n as i32),
                        [w as i32, h as i32],
                        png,
                    )?;
                    format!("![image]({src})")
                }
            };
            if !text.is_empty() {
                if !markdown.is_empty() {
                    markdown.push_str("\n\n");
                }
                markdown.push_str(&text);
            }
        }
        output.push_page(&markdown);
        Ok(())
    }
}

#[cfg(feature = "test-fixtures")]
pub(super) async fn fixture(
    client: &Client,
    bytes: Vec<u8>,
    recognition: serde_json::Value,
) -> Result<Extraction> {
    let page = Page {
        number: 1,
        image: image::load_from_memory_with_format(&bytes, image::ImageFormat::Png)?.into_rgb8(),
        regions: layout::fixture(recognition)?,
        correction: None,
    };
    let mut output = Extraction::new(false);
    page.append(client, &mut output).await?;
    Ok(output)
}
