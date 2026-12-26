//! Supply only the layout detections. The backend must crop the actual PNG,
//! send one image per prompt, and assemble a complete document in reading order.
use crate::{
    corpus::Document,
    harness::{until, Backend, Library},
    models,
};
use anyhow::{ensure, Context, Result};
use axum::{http::StatusCode, Json};
use base64::{engine::general_purpose::STANDARD, Engine};
use image::{imageops, ImageFormat, Rgb, RgbImage};
use serde_json::{json, Value};
use std::{
    io::Cursor,
    sync::{Arc, Mutex},
    time::Duration,
};
use tokio::sync::Barrier;

const TEXT: &str = "Text Recognition:";
const PAGE: [u32; 4] = [0, 0, 240, 320];
const OTSL: &str = "<otsl><fcel>Item<fcel>Qty<nl><fcel>Pencil<fcel>3<nl></otsl>";
const TABLE: &str = "| Item | Qty |\n| --- | --- |\n| Pencil | 3 |";

struct Attempt {
    prompt: &'static str,
    bounds: [u32; 4],
    output: Option<String>,
    truncated: bool,
    extended: bool,
    looping: bool,
    barrier: Option<Arc<Barrier>>,
}

fn call(prompt: &'static str, bounds: [u32; 4], output: Option<&str>) -> Attempt {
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

struct Reader<'a> {
    lib: &'a Library,
    backend: Backend,
    models: models::Runtime,
}

impl Reader<'_> {
    async fn check(
        &self,
        page: &RgbImage,
        recognition: Value,
        calls: Vec<Attempt>,
        expected: Option<&str>,
    ) -> Result<()> {
        let mut png = Cursor::new(Vec::new());
        page.write_to(&mut png, ImageFormat::Png)?;
        let doc = Document {
            name: "regions.png".into(),
            bytes: png.into_inner(),
            title: String::new(),
            record: json!({"pages":1,"markdown":"","recognition":recognition}),
        };
        self.lib.fixtures(&[(doc.key(), doc.record.clone())])?;
        *self.models.ocr.0.lock().unwrap() = Expected {
            page: page.clone(),
            calls,
            error: None,
        };
        let id = self.backend.upload(&doc).await?;
        // A rejected transcript can be terminal or eligible for a retry.
        // Observe its first durable outcome, then remove the disposable job.
        let db = self.backend.db()?;
        until("first OCR attempt", || {
            Ok(db.query_row(
                "SELECT status<>'processing' OR EXISTS(
                  SELECT 1 FROM ingest_jobs WHERE document_id=?1 AND attempts>0)
                FROM documents WHERE id=?1",
                [id],
                |r| r.get(0),
            )?)
        })
        .await?;
        {
            let script = self.models.ocr.0.lock().unwrap();
            ensure!(script.error.is_none(), "OCR wire error: {:?}", script.error);
            ensure!(
                script.calls.is_empty(),
                "missing {} OCR requests for {recognition}",
                script.calls.len()
            );
        }
        let detail = self.backend.json(&format!("/documents/{id}")).await?;
        if let Some(markdown) = expected {
            ensure!(
                detail["content"] == markdown && detail["status"] == "ready",
                "unexpected OCR result: {detail}"
            );
            ensure!(
                detail["page_ranges"]
                    == json!([{"page":1,"start":0,"end":markdown.chars().count()}])
            );
            self.backend.wait(1, 10).await?;
        } else {
            ensure!(
                detail["status"] != "ready"
                    && detail["content"] == ""
                    && detail["page_ranges"] == json!([]),
                "published incomplete OCR"
            );
        }
        self.backend.delete(id).await?;
        Ok(())
    }
}

pub async fn run(lib: &Library) -> Result<()> {
    let runtime = models::start().await?;
    let backend = Backend::configured(
        lib.root.join("recognition"),
        &lib.runtime.url,
        &[
            ("LOOM_OCR_URL", &runtime.url),
            ("LOOM_OCR_MODEL", "fixture-unavailable"),
            ("LOOM_OCR_API_KEY", "synthetic-ocr"),
            ("LOOM_OCR_CONCURRENCY", "4"),
        ],
    )
    .await?;
    // The live model change must keep the role's private endpoint and key.
    super::settings::save(&backend, &json!({"ocr":"fixture-ocr"})).await?;
    let reader = Reader {
        lib,
        backend,
        models: runtime,
    };
    let page = RgbImage::from_fn(240, 320, |x, y| {
        let width = if y < 160 { 180 } else { 220 };
        if (20..width).contains(&x) && (24..136).contains(&(y % 160)) && y % 12 < 4 {
            Rgb([0; 3])
        } else {
            Rgb([255; 3])
        }
    });

    let table = json!({"regions":[{"kind":"table","bbox":PAGE}]});
    reader
        .check(
            &page,
            table.clone(),
            vec![call("Table Recognition:", PAGE, Some(OTSL))],
            Some(TABLE),
        )
        .await?;
    let merged = "<otsl><fcel>A & <B><lcel><fcel>Qty<nl><ucel><xcel><fcel>3<nl></otsl>";
    reader
        .check(
            &page,
            table.clone(),
            vec![call("Table Recognition:", PAGE, Some(merged))],
            Some("<table>\n<tr><td colspan=\"2\" rowspan=\"2\">A &amp; &lt;B&gt;</td><td>Qty</td></tr>\n<tr><td>3</td></tr>\n</table>"),
        )
        .await?;
    reader
        .check(
            &page,
            table.clone(),
            vec![
                call(
                    "Table Recognition:",
                    PAGE,
                    Some("<otsl><fcel>A<lcel><nl><ucel><fcel>B</otsl>"),
                ),
                call(TEXT, PAGE, Some("A B")),
            ],
            Some("A B"),
        )
        .await?;
    reader
        .check(
            &page,
            table,
            vec![
                call("Table Recognition:", PAGE, None),
                call(TEXT, PAGE, Some("Pencil 3")),
            ],
            Some("Pencil 3"),
        )
        .await?;

    let chart = json!({"regions":[{"kind":"chart","bbox":PAGE}]});
    reader
        .check(
            &page,
            chart,
            vec![call("Chart to Table:", PAGE, Some(OTSL))],
            Some(TABLE),
        )
        .await?;

    // A detector miss uses the full sheet. A failed read can split at the
    // blank central strip, but both halves must succeed before publication.
    let fallback = json!({"regions":[]});
    for (last, expected) in [
        (Some("Total 3"), Some("Café 💡\n\nTotal 3")),
        (Some(""), None),
    ] {
        reader
            .check(
                &page,
                fallback.clone(),
                vec![
                    call(TEXT, PAGE, None),
                    call(TEXT, [0, 0, 240, 160], Some("Café 💡")),
                    call(TEXT, [0, 160, 240, 320], last),
                ],
                expected,
            )
            .await?;
    }

    // Reverse the layout model's detection order and supply a cycle in its
    // successor graph. The barrier requires actual concurrent requests.
    let heading = [0, 0, 240, 64];
    let text = [10, 70, 238, 132];
    let formula = [20, 144, 224, 220];
    let seal = [30, 230, 195, 310];
    let order = json!({
        "queries":[1,6,8,9],
        "relative":[[9,1,3.0],[9,6,3.0],[9,8,3.0]],
        "successor":[[8,6,0.9],[6,1,0.8],[1,8,0.2]]
    });
    let mixed = json!({"order":order,"regions":[
        {"kind":"seal","bbox":seal},{"kind":"formula","bbox":formula},
        {"kind":"text","bbox":text},{"kind":"heading","bbox":heading}
    ]});
    let both = Arc::new(Barrier::new(2));
    reader
        .check(
            &page,
            mixed,
            vec![
                Attempt {
                    barrier: Some(both.clone()),
                    ..call(TEXT, heading, Some("Parts list"))
                },
                Attempt {
                    barrier: Some(both),
                    ..call(TEXT, text, Some("Café 💡"))
                },
                call("Formula Recognition:", formula, Some("$$x+1$$")),
                call("Seal Recognition:", seal, Some("Approved")),
            ],
            Some("# Parts list\n\nCafé 💡\n\n$$x+1$$\n\nApproved"),
        )
        .await?;

    // Exercise a non-table, text-only page with visual and reading order
    // opposed. The ignored margin must not become a recognition request.
    let first = [20, 184, 220, 296];
    let second = [20, 24, 180, 136];
    for (last, expected) in [("Second", Some("First\n\nSecond")), ("", None)] {
        let text = json!({"regions":[{"kind":"ignore","bbox":[0,0,240,20]},
            {"kind":"text","bbox":first},{"kind":"text","bbox":second}]});
        reader
            .check(
                &page,
                text,
                vec![
                    call(TEXT, first, Some("First")),
                    call(TEXT, second, Some(last)),
                ],
                expected,
            )
            .await?;
    }

    // A vertical rule prevents splitting. Context exhaustion may trigger one
    // larger request, and only looping output requires sampling changes.
    let mut ruled = page;
    for y in 0..ruled.height() {
        ruled.put_pixel(12, y, Rgb([0; 3]));
    }
    let repeat = "stuck row\n".repeat(200);
    let repeated_lines = ["Repeated text from a synthetic form"; 20].join("\n");
    for (looping, output, expected) in [
        (false, Some("Complete ledger"), Some("Complete ledger")),
        (true, Some("Only one row"), Some("Only one row")),
        (false, Some("  "), None),
        (true, None, None),
        (true, Some(repeated_lines.as_str()), None),
    ] {
        let partial = if looping {
            repeat.as_str()
        } else {
            "partial heading"
        };
        reader
            .check(
                &ruled,
                fallback.clone(),
                vec![
                    Attempt {
                        truncated: true,
                        ..call(TEXT, PAGE, Some(partial))
                    },
                    Attempt {
                        extended: true,
                        looping,
                        ..call(TEXT, PAGE, output)
                    },
                ],
                expected,
            )
            .await?;
    }
    reader
        .check(
            &ruled,
            fallback.clone(),
            vec![call(TEXT, PAGE, Some(&repeated_lines))],
            Some(&repeated_lines),
        )
        .await?;
    reader
        .check(&ruled, fallback, vec![call(TEXT, PAGE, None)], None)
        .await?;
    lib.fixtures(&[])?;
    let reset = super::settings::save(&reader.backend, &json!({})).await?;
    ensure!(reset["effective"]["ocr"] == "fixture-unavailable");
    reader.backend.audit()?;
    println!("ok   per-region OCR, reading order, cropped PNGs, text and table recovery, incomplete page rejection");
    Ok(())
}
