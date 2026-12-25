//! Orientation belongs to a physical sheet, even if the sheet has no text.
use anyhow::{ensure, Result};
use serde::{Deserialize, Serialize};

#[derive(Clone, Copy, Deserialize, Serialize)]
pub(super) struct PageCorrection {
    pub(super) page: u32,
    pub(super) clockwise: u16,
    pub(super) confidence: f32,
    pub(super) deskew: f32,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(transparent)]
pub(crate) struct PageCorrections(pub(super) Vec<PageCorrection>);

impl PageCorrections {
    pub fn validate(&self, pages: u32) -> Result<()> {
        let mut previous = 0;
        for c in &self.0 {
            ensure!(
                previous < c.page
                    && c.page <= pages
                    && matches!(c.clockwise, 0 | 90 | 180 | 270)
                    && (0.0..=1.0).contains(&c.confidence)
                    && (c.clockwise == 0 || c.confidence >= 0.9)
                    && (-5.0..=5.0).contains(&c.deskew)
                    && (c.clockwise != 0 || c.deskew != 0.0),
                "Invalid OCR page correction"
            );
            previous = c.page;
        }
        Ok(())
    }

    pub fn restore(raw: Option<&str>, pages: u32) -> Result<Self> {
        let map: Self = serde_json::from_str(raw.unwrap_or("[]"))?;
        map.validate(pages)?;
        Ok(map)
    }

    pub fn json(&self) -> Result<Option<String>> {
        Ok((!self.0.is_empty())
            .then(|| serde_json::to_string(self))
            .transpose()?)
    }

    fn lookup(&self, page: u32) -> Option<PageCorrection> {
        self.0
            .binary_search_by_key(&page, |c| c.page)
            .ok()
            .map(|i| self.0[i])
    }

    pub fn at(&self, page: u32) -> (u16, f32) {
        self.lookup(page)
            .map_or((0, 0.0), |c| (c.clockwise, c.deskew))
    }

    pub fn append(&mut self, source: Self, offset: u32, order: Option<&[u32]>) {
        if let Some(order) = order {
            for (index, &page) in order.iter().enumerate() {
                if let Some(c) = source.lookup(page) {
                    self.0.push(PageCorrection {
                        page: offset + index as u32 + 1,
                        ..c
                    });
                }
            }
        } else {
            self.0.extend(source.0.into_iter().map(|c| PageCorrection {
                page: offset + c.page,
                ..c
            }));
        }
    }
}
