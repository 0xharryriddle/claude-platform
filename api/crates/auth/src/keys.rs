//! API key format: `sk-plat-` + 43 random base62 characters (≈256 bits).
//! Only the SHA-256 is stored: for a high-entropy random secret a fast hash
//! is enough; slow password hashes exist for human-chosen passwords.

use rand::Rng;
use sha2::{Digest, Sha256};

pub const PREFIX: &str = "sk-plat-";
const ALPHABET: &[u8] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";

pub fn generate() -> String {
    let mut rng = rand::rng();
    let tail: String = (0..43)
        .map(|_| ALPHABET[rng.random_range(0..ALPHABET.len())] as char)
        .collect();
    format!("{PREFIX}{tail}")
}

pub fn hash(key: &str) -> [u8; 32] {
    Sha256::digest(key.as_bytes()).into()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn key_format_and_hash() {
        let (a, b) = (generate(), generate());
        assert!(a.starts_with(PREFIX));
        assert_eq!(a.len(), PREFIX.len() + 43);
        assert!(a[PREFIX.len()..].bytes().all(|c| c.is_ascii_alphanumeric()));
        assert_ne!(a, b);
        assert_eq!(hash(&a), hash(&a));
        assert_ne!(hash(&a), hash(&b));
    }
}
