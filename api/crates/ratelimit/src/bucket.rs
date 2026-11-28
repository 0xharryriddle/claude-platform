//! Pure model of the Lua script: three token buckets (RPM, input TPM,
//! output TPM), each holding up to its per-minute limit and refilling at
//! limit / 60 000 per millisecond. A reservation debits all three or none.

/// Wait reported when a single request needs more than a bucket can ever hold.
pub const NEVER_FITS_MS: u64 = 60_000;

#[derive(Debug, Clone, Copy, PartialEq)]
pub struct BucketState {
    pub tokens: f64,
    pub ts_ms: u64,
}

pub fn refill(state: BucketState, capacity: f64, now_ms: u64) -> BucketState {
    let elapsed = now_ms.saturating_sub(state.ts_ms) as f64;
    let tokens = (state.tokens + elapsed * capacity / 60_000.0).min(capacity);
    BucketState {
        tokens,
        ts_ms: now_ms.max(state.ts_ms),
    }
}

/// Debits `need` from every bucket, or returns the longest wait (ms) if any is short.
pub fn check(
    states: [BucketState; 3],
    caps: [f64; 3],
    need: [f64; 3],
    now_ms: u64,
) -> Result<[BucketState; 3], u64> {
    let now: [BucketState; 3] = std::array::from_fn(|i| refill(states[i], caps[i], now_ms));
    let wait = (0..3)
        .filter(|&i| need[i] > now[i].tokens)
        .map(|i| {
            if need[i] > caps[i] {
                NEVER_FITS_MS
            } else {
                ((need[i] - now[i].tokens) * 60_000.0 / caps[i]).ceil() as u64
            }
        })
        .max();
    match wait {
        Some(ms) => Err(ms),
        None => Ok(std::array::from_fn(|i| BucketState {
            tokens: now[i].tokens - need[i],
            ts_ms: now[i].ts_ms,
        })),
    }
}

/// Adds `amount` back to every bucket, capped at capacity.
pub fn refund(
    states: [BucketState; 3],
    caps: [f64; 3],
    amount: [f64; 3],
    now_ms: u64,
) -> [BucketState; 3] {
    std::array::from_fn(|i| {
        let b = refill(states[i], caps[i], now_ms);
        BucketState {
            tokens: (b.tokens + amount[i]).min(caps[i]),
            ts_ms: b.ts_ms,
        }
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    const CAPS: [f64; 3] = [60.0, 6000.0, 600.0];

    fn full(now: u64) -> [BucketState; 3] {
        CAPS.map(|c| BucketState {
            tokens: c,
            ts_ms: now,
        })
    }

    #[test]
    fn refills_linearly() {
        let empty = BucketState {
            tokens: 0.0,
            ts_ms: 0,
        };
        assert_eq!(refill(empty, 60.0, 30_000).tokens, 30.0);
        assert_eq!(
            refill(empty, 60.0, 120_000).tokens,
            60.0,
            "capped at capacity"
        );
    }

    #[test]
    fn debits_all_buckets() {
        let s = check(full(0), CAPS, [1.0, 100.0, 50.0], 0).unwrap();
        assert_eq!(s.map(|b| b.tokens), [59.0, 5900.0, 550.0]);
    }

    #[test]
    fn denies_without_debiting_any_bucket() {
        let mut s = full(0);
        s[2].tokens = 10.0; // output bucket nearly empty
        let wait = check(s, CAPS, [1.0, 100.0, 50.0], 0).unwrap_err();
        // 40 tokens short at 600/min = 10 per second → 4 s
        assert_eq!(wait, 4_000);
        // nothing was taken: the same request with enough output budget succeeds
        s[2].tokens = 50.0;
        assert!(check(s, CAPS, [1.0, 100.0, 50.0], 0).is_ok());
    }

    #[test]
    fn need_above_capacity_never_fits() {
        assert_eq!(
            check(full(0), CAPS, [1.0, 1.0, 601.0], 0).unwrap_err(),
            NEVER_FITS_MS
        );
    }

    #[test]
    fn refund_caps_at_capacity() {
        let s = check(full(0), CAPS, [1.0, 100.0, 50.0], 0).unwrap();
        let r = refund(s, CAPS, [5.0, 500.0, 500.0], 0);
        assert_eq!(r.map(|b| b.tokens), CAPS);
    }
}
