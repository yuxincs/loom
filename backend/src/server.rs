//! The browser stays on loopback. Only the TLS listener serves devices,
//! using the same routes but with a mandatory credential on every request.
use crate::{
    auth::{self, Access},
    App,
};
use anyhow::{ensure, Context, Result};
use axum::{
    http::{header, HeaderValue},
    middleware, Router,
};
use axum_server::tls_rustls::{RustlsAcceptor, RustlsConfig};
use std::{env, net::SocketAddr};
use tokio::net::TcpListener;
use tower_http::{
    services::{ServeDir, ServeFile},
    set_header::SetResponseHeaderLayer,
};

// Only public assets belong on the browser listener. In particular an old
// api/dist/ai.json must stay unreachable even before the docs are rebuilt.
fn public_docs() -> Router {
    let mut docs = Router::new()
        .route(
            "/docs",
            axum::routing::get(|| async { axum::response::Redirect::permanent("/docs/") }),
        )
        .route_service("/docs/", ServeFile::new("api/dist/index.html"));
    for file in [
        "index.html",
        "core.json",
        "swagger-ui.css",
        "swagger-ui-bundle.js",
        "LICENSE",
    ] {
        docs = docs.route_service(
            &format!("/docs/{file}"),
            ServeFile::new(format!("api/dist/{file}")),
        );
    }
    docs.route(
        "/docs/{*path}",
        axum::routing::any(|| async { axum::http::StatusCode::NOT_FOUND }),
    )
}

pub struct Listeners {
    local: TcpListener,
    mobile: Option<axum_server::Server<SocketAddr, RustlsAcceptor>>,
}

impl Listeners {
    pub async fn bind() -> Result<Self> {
        let bind = env::var("LOOM_BIND").unwrap_or_else(|_| "127.0.0.1:8020".into());
        // Do not allow a plaintext socket on the LAN. A Host header alone
        // cannot establish that the caller is local.
        let addr = match bind.strip_prefix("localhost:") {
            Some(port) => SocketAddr::from((
                [127, 0, 0, 1],
                port.parse::<u16>().context("Invalid LOOM_BIND port")?,
            )),
            None => bind
                .parse()
                .context("Expected a loopback address and port for LOOM_BIND")?,
        };
        ensure!(
            addr.ip().is_loopback(),
            "LOOM_BIND must use loopback. Use LOOM_HTTPS_BIND with a certificate and key for device access."
        );
        let mobile = match (
            env::var_os("LOOM_HTTPS_BIND"),
            env::var_os("LOOM_TLS_CERT"),
            env::var_os("LOOM_TLS_KEY"),
        ) {
            (None, None, None) => None,
            (Some(bind), Some(cert), Some(key)) => {
                let addr = bind
                    .to_str()
                    .context("Invalid LOOM_HTTPS_BIND")?
                    .parse::<SocketAddr>()
                    .context("Expected an IP address and port for LOOM_HTTPS_BIND")?;
                let config = RustlsConfig::from_pem_file(cert, key)
                    .await
                    .context("Read the Loom TLS certificate chain and private key")?;
                let listener = std::net::TcpListener::bind(addr).context("Bind LOOM_HTTPS_BIND")?;
                Some(axum_server::from_tcp_rustls(listener, config)?)
            }
            _ => anyhow::bail!(
                "Device access requires LOOM_HTTPS_BIND, LOOM_TLS_CERT and LOOM_TLS_KEY together"
            ),
        };
        let local = TcpListener::bind(addr).await.context("Bind LOOM_BIND")?;
        Ok(Self { local, mobile })
    }

    pub async fn serve(self, app: App, api: Router) -> Result<()> {
        let routes = |access| {
            let protected = api
                .clone()
                .layer(middleware::from_fn_with_state(
                    (app.clone(), access),
                    auth::authorize,
                ))
                .layer(SetResponseHeaderLayer::overriding(
                    header::CACHE_CONTROL,
                    HeaderValue::from_static("private, no-store"),
                ));
            // Alias the same protected handlers for installed clients. Redirects
            // would break uploads, range requests and clients that reject them.
            let router = Router::new()
                .nest("/api/v1", protected.clone())
                .nest("/api", protected);
            let router = match access {
                Access::Loopback => router
                    .merge(public_docs())
                    .fallback_service(ServeDir::new("frontend/dist")),
                Access::Device => router,
            };
            router.layer(SetResponseHeaderLayer::overriding(
                header::X_CONTENT_TYPE_OPTIONS,
                HeaderValue::from_static("nosniff"),
            ))
        };
        let local = axum::serve(self.local, routes(Access::Loopback));
        if let Some(mobile) = self.mobile {
            let devices = mobile.serve(routes(Access::Device).into_make_service());
            tokio::try_join!(async { local.await }, devices)?;
        } else {
            local.await?;
        }
        Ok(())
    }
}
