//! Provider errors cross worker, HTTP and CLI boundaries. Retain only the
//! facts used by retry policies. Even a URL-stripped reqwest error can carry
//! a server-supplied reason phrase or a transport error containing the host.
use anyhow::{ensure, Result};
use reqwest::{RequestBuilder, Response};
use serde::de::DeserializeOwned;
use std::fmt;

#[derive(Debug)]
pub(crate) enum ProviderError {
    Status(u16),
    Timeout,
    Connect,
    Body,
    Decode,
    Request,
}

impl From<reqwest::Error> for ProviderError {
    fn from(error: reqwest::Error) -> Self {
        if let Some(status) = error.status() {
            Self::Status(status.as_u16())
        } else if error.is_timeout() {
            Self::Timeout
        } else if error.is_connect() {
            Self::Connect
        } else if error.is_body() {
            Self::Body
        } else if error.is_decode() {
            Self::Decode
        } else {
            Self::Request
        }
    }
}

impl fmt::Display for ProviderError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Status(code) => write!(f, "Provider returned HTTP {code}"),
            Self::Timeout => f.write_str("Provider request timed out"),
            Self::Connect => f.write_str("Provider connection failed"),
            Self::Body => f.write_str("Provider transfer failed"),
            Self::Decode => f.write_str("Could not decode provider response"),
            Self::Request => f.write_str("Provider request failed"),
        }
    }
}

impl std::error::Error for ProviderError {}

pub(crate) async fn send(request: RequestBuilder) -> Result<Response, ProviderError> {
    Ok(request.send().await?.error_for_status()?)
}

pub(super) async fn response<T: DeserializeOwned>(request: RequestBuilder) -> Result<T> {
    let mut res = send(request).await?;
    ensure!(res.status().is_success(), "Provider rejected request");
    let mut bytes = Vec::new();
    while let Some(chunk) = res.chunk().await.map_err(ProviderError::from)? {
        ensure!(
            bytes.len() + chunk.len() <= 8 * 1024 * 1024,
            "Provider response too large"
        );
        bytes.extend_from_slice(&chunk);
    }
    serde_json::from_slice(&bytes).map_err(|_| anyhow::anyhow!("Invalid provider JSON response"))
}
