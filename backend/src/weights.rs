//! The same pins drive model acquisition and local OCR initialization.
use sha2::{Digest, Sha256};
use std::{
    fs::File,
    io::{self, Read},
    path::{Path, PathBuf},
};

pub fn files() -> impl Iterator<Item = (&'static str, &'static str)> {
    include_str!("../models.lock").lines().map(|line| {
        let mut fields = line.split_ascii_whitespace();
        (fields.next().unwrap(), fields.next().unwrap())
    })
}

pub fn verified(root: &Path, name: &str) -> io::Result<PathBuf> {
    let (expected, _) = files()
        .find(|(_, file)| *file == name)
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidInput, "unlisted model"))?;
    let mut buffer = vec![0; 1024 * 1024];
    let path = root.join(name);
    let mut file = File::open(&path)
        .map_err(|e| io::Error::new(e.kind(), format!("{}: {e}", path.display())))?;
    let mut hash = Sha256::new();
    loop {
        let n = file.read(&mut buffer)?;
        if n == 0 {
            break;
        }
        hash.update(&buffer[..n]);
    }
    if hex::encode(hash.finalize()) != expected {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("SHA-256 mismatch for {}", path.display()),
        ));
    }
    Ok(path)
}
