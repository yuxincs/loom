//! Deterministic OCR provider with scripted crop, prompt and retry responses.
use anyhow::{ensure, Context, Result};
use axum::{http::StatusCode, Json};
use base64::{engine::general_purpose::STANDARD, Engine};
use image::{imageops, ImageFormat, Rgb, RgbImage};
use serde_json::{json, Value};
use std::{
    sync::{Arc, Mutex},
    time::Duration,
};
use tokio::sync::Barrier;

pub(crate) struct Attempt {
    pub prompt: &'static str,
    pub bounds: [u32; 4],
    pub output: Option<String>,
    pub truncated: bool,
    pub extended: bool,
    pub looping: bool,
    pub barrier: Option<Arc<Barrier>>,
}

pub(crate) fn call(prompt: &'static str, bounds: [u32; 4], output: Option<&str>) -> Attempt {
    Attempt {
        prompt,
        bounds,
        output: output.map(str::to_owned),
        truncated: false,
        extended: false,
        looping: false,
        barrier: None,
    }
}

#[derive(Default)]
struct Expected {
    page: RgbImage,
    calls: Vec<Attempt>,
    error: Option<String>,
}

impl Expected {
    fn take(&mut self, body: &Value) -> Result<Attempt> {
        let messages = body["messages"].as_array().context("OCR messages")?;
        ensure!(messages.len() == 1 && messages[0]["role"] == "user");
        let content = messages[0]["content"]
            .as_array()
            .context("OCR user content")?;
        ensure!(
            content.len() == 2 && content[0]["type"] == "image_url" && content[1]["type"] == "text"
        );
        let encoded = content[0]["image_url"]["url"]
            .as_str()
            .and_then(|url| url.strip_prefix("data:image/png;base64,"))
            .context("OCR PNG data URL")?;
        let pixels =
            image::load_from_memory_with_format(&STANDARD.decode(encoded)?, ImageFormat::Png)?
                .into_rgb8();
        // Different regions may arrive in any order. Retries on one crop
        // must follow their script, including prompt changes.
        let index = self
            .calls
            .iter()
            .position(|call| {
                let [left, top, right, bottom] = call.bounds;
                let expected =
                    imageops::crop_imm(&self.page, left, top, right - left, bottom - top)
                        .to_image();
                if call.looping {
                    let mut padded = RgbImage::from_pixel(
                        expected.width() + 32,
                        expected.height() + 32,
                        Rgb([255; 3]),
                    );
                    imageops::replace(&mut padded, &expected, 16, 16);
                    pixels == padded
                } else {
                    pixels == expected
                }
            })
            .context("unexpected OCR image crop")?;
        let attempt = self.calls.remove(index);
        ensure!(
            content[1]["text"] == attempt.prompt,
            "unexpected OCR prompt {}",
            content[1]["text"]
        );
        let tokens = if attempt.extended { 16384 } else { 8192 };
        ensure!(
            body["max_tokens"] == tokens,
            "unexpected token limit {}",
            body["max_tokens"]
        );
        ensure!(body["temperature"].as_f64() == Some(0.0));
        ensure!(
            body["frequency_penalty"].as_f64().unwrap_or(0.0)
                == if attempt.looping { 0.8 } else { 0.0 }
        );
        Ok(attempt)
    }
}

#[derive(Clone, Default)]
pub struct Script(Arc<Mutex<Expected>>);

impl Script {
    pub fn expect(&self, page: &RgbImage, calls: Vec<Attempt>) {
        *self.0.lock().unwrap() = Expected {
            page: page.clone(),
            calls,
            error: None,
        };
    }

    pub fn verify(&self) -> Result<()> {
        let script = self.0.lock().unwrap();
        ensure!(script.error.is_none(), "OCR wire error: {:?}", script.error);
        ensure!(
            script.calls.is_empty(),
            "missing {} OCR requests",
            script.calls.len()
        );
        Ok(())
    }

    pub async fn respond(&self, body: &Value) -> Result<Json<Value>, StatusCode> {
        let attempt = {
            let mut script = self.0.lock().unwrap();
            script.take(body).map_err(|e| {
                script.error.get_or_insert_with(|| format!("{e:#}"));
                StatusCode::BAD_REQUEST
            })?
        };
        if let Some(barrier) = attempt.barrier {
            tokio::time::timeout(Duration::from_secs(3), barrier.wait())
                .await
                .map_err(|_| StatusCode::GATEWAY_TIMEOUT)?;
        }
        let text = attempt.output.ok_or(StatusCode::INTERNAL_SERVER_ERROR)?;
        let reason = if attempt.truncated { "length" } else { "stop" };
        Ok(Json(
            json!({"model":body["model"],"choices":[{"index":0,"finish_reason":reason,"message":{"role":"assistant","content":text}}]}),
        ))
    }
}
