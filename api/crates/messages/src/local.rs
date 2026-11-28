//! The local tier: answers that never leave the process. A network call to
//! auth or ratelimit costs ~0.5 ms; a HashMap lookup ~50 ns.

use std::collections::{HashMap, HashSet};
use std::sync::Mutex;
use std::time::{Duration, Instant};

use proto::platform::Cost;

use crate::deps::OrgInfo;

pub const AUTH_TTL: Duration = Duration::from_secs(60);
pub const AUTH_NEGATIVE_TTL: Duration = Duration::from_secs(30);

#[derive(Default)]
pub struct Local {
    pub auth: AuthCache,
    pub quota: Quota,
}

/// Verified keys for 60 s (so a revoked key may live up to one TTL), unknown
/// keys for 30 s (so key guessing cannot hammer the auth service).
/// Key hash → (verified org or `None` for an unknown key, when it was cached).
type AuthEntries = HashMap<[u8; 32], (Option<OrgInfo>, Instant)>;

#[derive(Default)]
pub struct AuthCache {
    entries: Mutex<AuthEntries>,
}

impl AuthCache {
    /// `Some(answer)` for a fresh entry.
    pub fn get(&self, hash: &[u8; 32]) -> Option<Option<OrgInfo>> {
        let entries = self.entries.lock().expect("auth cache poisoned");
        let (org, at) = entries.get(hash)?;
        let ttl = if org.is_some() {
            AUTH_TTL
        } else {
            AUTH_NEGATIVE_TTL
        };
        (at.elapsed() < ttl).then(|| org.clone())
    }

    /// A previously verified org regardless of age (used only while auth is down).
    pub fn stale(&self, hash: &[u8; 32]) -> Option<OrgInfo> {
        self.entries
            .lock()
            .expect("auth cache poisoned")
            .get(hash)
            .and_then(|(o, _)| o.clone())
    }

    pub fn put(&self, hash: [u8; 32], org: Option<OrgInfo>) {
        // ponytail: unbounded map; add eviction if the key population grows large
        self.entries
            .lock()
            .expect("auth cache poisoned")
            .insert(hash, (org, Instant::now()));
    }
}

#[derive(Default)]
pub struct Quota {
    deny_until: Mutex<HashMap<String, Instant>>,
    leases: Mutex<HashMap<String, (Cost, Instant)>>,
    leasing: Mutex<HashSet<String>>,
}

impl Quota {
    /// Milliseconds left on a recent 429 for this org.
    pub fn deny_remaining_ms(&self, org: &str) -> Option<u32> {
        let until = *self.deny_until.lock().expect("quota poisoned").get(org)?;
        let left = until.checked_duration_since(Instant::now())?;
        Some(left.as_millis().max(1) as u32)
    }

    pub fn set_deny(&self, org: &str, ms: u32) {
        let until = Instant::now() + Duration::from_millis(ms as u64);
        self.deny_until
            .lock()
            .expect("quota poisoned")
            .insert(org.to_string(), until);
    }

    /// Pays `cost` from a live lease, if it covers every dimension.
    pub fn try_spend(&self, org: &str, cost: Cost) -> bool {
        let mut leases = self.leases.lock().expect("quota poisoned");
        let Some((left, expires)) = leases.get_mut(org) else {
            return false;
        };
        let covers = left.requests >= cost.requests
            && left.input_tokens >= cost.input_tokens
            && left.output_tokens >= cost.output_tokens;
        if Instant::now() >= *expires || !covers {
            return false;
        }
        left.requests -= cost.requests;
        left.input_tokens -= cost.input_tokens;
        left.output_tokens -= cost.output_tokens;
        true
    }

    /// True if the caller should fetch a lease now (none live, none in flight).
    pub fn should_lease(&self, org: &str) -> bool {
        let live = self
            .leases
            .lock()
            .expect("quota poisoned")
            .get(org)
            .is_some_and(|(_, e)| Instant::now() < *e);
        !live
            && self
                .leasing
                .lock()
                .expect("quota poisoned")
                .insert(org.to_string())
    }

    pub fn add_lease(&self, org: &str, granted: Cost, ttl: Duration) {
        self.leasing.lock().expect("quota poisoned").remove(org);
        if granted != Cost::default() {
            self.leases
                .lock()
                .expect("quota poisoned")
                .insert(org.to_string(), (granted, Instant::now() + ttl));
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn lease_spends_until_exhausted() {
        let q = Quota::default();
        let one = Cost {
            requests: 1,
            input_tokens: 10,
            output_tokens: 10,
        };
        assert!(!q.try_spend("o", one));
        assert!(q.should_lease("o"));
        assert!(
            !q.should_lease("o"),
            "one lease request in flight at a time"
        );
        q.add_lease(
            "o",
            Cost {
                requests: 2,
                input_tokens: 100,
                output_tokens: 100,
            },
            Duration::from_secs(1),
        );
        assert!(q.try_spend("o", one));
        assert!(q.try_spend("o", one));
        assert!(!q.try_spend("o", one), "requests exhausted");
    }

    #[test]
    fn deny_expires() {
        let q = Quota::default();
        q.set_deny("o", 50);
        assert!(q.deny_remaining_ms("o").unwrap() <= 50);
        std::thread::sleep(Duration::from_millis(60));
        assert_eq!(q.deny_remaining_ms("o"), None);
    }
}
