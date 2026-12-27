//! Provision short-lived HTTPS credentials for the HTTP and simulator clients.
use crate::harness::{isolated, BINARY};
use anyhow::{ensure, Result};
use rcgen::{
    BasicConstraints, CertificateParams, CertifiedIssuer, DnType, ExtendedKeyUsagePurpose, IsCa,
    KeyPair, KeyUsagePurpose,
};
use reqwest::{Certificate, Client};
use serde::Deserialize;
use std::{
    fs,
    path::Path,
    time::{Duration, SystemTime},
};

#[derive(Deserialize)]
pub(super) struct Device {
    pub(super) id: i64,
    pub(super) name: String,
    pub(super) token: String,
}

// Keep the one-time credential in memory, out of fixture logs and snapshots.
pub(super) fn device(root: &Path, args: &[&str]) -> Result<Vec<u8>> {
    let output = isolated(BINARY, root).arg("device").args(args).output()?;
    ensure!(output.status.success(), "device command failed");
    Ok(output.stdout)
}

pub(super) fn create(root: &Path, name: &str) -> Result<Device> {
    let d: Device = serde_json::from_slice(&device(root, &["create", name])?)?;
    ensure!(d.id > 0 && d.name == name && d.token.len() >= 32);
    Ok(d)
}

pub fn simulator_token(root: &Path) -> Result<String> {
    Ok(create(root, "Loom UI tests")?.token)
}

// Use the same short-lived loopback certificate for the Rust and iOS suites.
// Keep the issuing key in memory. Only disposable simulators trust this root.
pub fn https(root: &Path) -> Result<Client> {
    let now = rcgen::date_time_ymd(1970, 1, 1)
        + SystemTime::now().duration_since(SystemTime::UNIX_EPOCH)?;
    let mut ca = CertificateParams::default();
    ca.distinguished_name
        .push(DnType::CommonName, "Loom test CA");
    ca.is_ca = IsCa::Ca(BasicConstraints::Constrained(0));
    ca.key_usages = vec![KeyUsagePurpose::KeyCertSign];
    ca.not_before = now - Duration::from_secs(300);
    ca.not_after = now + Duration::from_secs(86400);
    let mut server = CertificateParams::new(vec!["127.0.0.1".to_owned()])?;
    server.not_before = ca.not_before;
    server.not_after = ca.not_after;
    server
        .distinguished_name
        .push(DnType::CommonName, "127.0.0.1");
    server.key_usages = vec![KeyUsagePurpose::DigitalSignature];
    server.extended_key_usages = vec![ExtendedKeyUsagePurpose::ServerAuth];
    server.use_authority_key_identifier_extension = true;
    let issuer = CertifiedIssuer::self_signed(ca, KeyPair::generate()?)?;
    let key = KeyPair::generate()?;
    let cert = server.signed_by(&key, &issuer)?;

    fs::create_dir_all(root)?;
    fs::write(root.join("root.cer"), issuer.der())?;
    fs::write(root.join("cert.pem"), cert.pem())?;
    fs::write(root.join("key.pem"), key.serialize_pem())?;
    Ok(Client::builder()
        .no_proxy()
        .https_only(true)
        .tls_built_in_root_certs(false)
        .add_root_certificate(Certificate::from_der(issuer.der())?)
        .timeout(Duration::from_secs(20))
        .build()?)
}
