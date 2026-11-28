//! In-memory stand-ins for every dependency, for tests and benchmarks.

use std::collections::HashMap;
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Duration;

use futures::StreamExt;
use proto::platform::{Cost, Limits};

use crate::app::key_hash;
use crate::deps::*;
use crate::tokenizer::Tokenizer;

pub const TEST_LIMITS: Limits = Limits {
    rpm: 60,
    input_tpm: 100_000,
    output_tpm: 20_000,
};

/// SmolLM2's tokenizer from the Inference Layer's model directory
/// (or `TOKENIZER_PATH`).
pub fn test_tokenizer() -> Arc<Tokenizer> {
    static T: OnceLock<Arc<Tokenizer>> = OnceLock::new();
    T.get_or_init(|| {
        let path = std::env::var("TOKENIZER_PATH")
            .map(PathBuf::from)
            .unwrap_or_else(|_| {
                PathBuf::from(env!("CARGO_MANIFEST_DIR"))
                    .join("../../../inference/models/smollm2-135m/tokenizer.json")
            });
        assert!(
            path.exists(),
            "{} missing: run inference/scripts/fetch-model.sh first",
            path.display()
        );
        Arc::new(Tokenizer::from_file(&path).expect("load tokenizer"))
    })
    .clone()
}

#[derive(Default)]
pub struct FakeAuth {
    keys: HashMap<[u8; 32], OrgInfo>,
    pub calls: AtomicUsize,
    pub down: AtomicBool,
}

impl FakeAuth {
    pub fn with_key(key: &str, org: &str) -> Self {
        Self::with_key_limits(key, org, TEST_LIMITS)
    }

    pub fn with_key_limits(key: &str, org: &str, limits: Limits) -> Self {
        let mut keys = HashMap::new();
        keys.insert(
            key_hash(key),
            OrgInfo {
                org_id: org.into(),
                limits,
            },
        );
        Self {
            keys,
            ..Default::default()
        }
    }
}

#[tonic::async_trait]
impl AuthClient for FakeAuth {
    async fn verify(&self, key_hash: [u8; 32]) -> Result<Option<OrgInfo>, DepError> {
        self.calls.fetch_add(1, Ordering::SeqCst);
        if self.down.load(Ordering::SeqCst) {
            return Err(DepError::Unavailable);
        }
        Ok(self.keys.get(&key_hash).cloned())
    }
}

#[derive(Default)]
pub struct FakeRateLimit {
    deny_ms: Mutex<Option<u32>>,
    pub down: AtomicBool,
    /// Sleep this long in `reserve` (to exercise caller timeouts).
    pub delay: Mutex<Duration>,
    reserves: Mutex<Vec<Cost>>,
    refunds: Mutex<Vec<Cost>>,
    leases: Mutex<Vec<Cost>>,
}

impl FakeRateLimit {
    pub fn deny_for_ms(&self, ms: u32) {
        *self.deny_ms.lock().unwrap() = Some(ms);
    }
    pub fn allow(&self) {
        *self.deny_ms.lock().unwrap() = None;
    }
    pub fn reserves(&self) -> Vec<Cost> {
        self.reserves.lock().unwrap().clone()
    }
    pub fn refunds(&self) -> Vec<Cost> {
        self.refunds.lock().unwrap().clone()
    }
    pub fn leases(&self) -> Vec<Cost> {
        self.leases.lock().unwrap().clone()
    }
}

#[tonic::async_trait]
impl RateLimitClient for FakeRateLimit {
    async fn reserve(&self, _org: &OrgInfo, cost: Cost) -> Result<Decision, DepError> {
        let delay = *self.delay.lock().unwrap();
        if !delay.is_zero() {
            tokio::time::sleep(delay).await;
        }
        if self.down.load(Ordering::SeqCst) {
            return Err(DepError::Unavailable);
        }
        self.reserves.lock().unwrap().push(cost);
        Ok(match *self.deny_ms.lock().unwrap() {
            Some(ms) => Decision {
                allowed: false,
                retry_after_ms: ms,
            },
            None => Decision {
                allowed: true,
                retry_after_ms: 0,
            },
        })
    }

    async fn refund(&self, _org: &OrgInfo, cost: Cost) {
        self.refunds.lock().unwrap().push(cost);
    }

    async fn lease(&self, _org: &OrgInfo, want: Cost) -> Result<Cost, DepError> {
        if self.down.load(Ordering::SeqCst) {
            return Err(DepError::Unavailable);
        }
        self.leases.lock().unwrap().push(want);
        Ok(if self.deny_ms.lock().unwrap().is_some() {
            Cost::default()
        } else {
            want
        })
    }
}

#[derive(Default)]
pub struct FakeSafety {
    words: Vec<String>,
    pub input_down: AtomicBool,
    pub output_down: AtomicBool,
    pub output_checks: Arc<AtomicUsize>,
}

impl FakeSafety {
    pub fn blocking(words: &[&str]) -> Self {
        Self {
            words: words.iter().map(|w| w.to_string()).collect(),
            ..Default::default()
        }
    }
}

struct FakeGuard {
    words: Vec<String>,
    checks: Arc<AtomicUsize>,
}

#[tonic::async_trait]
impl OutputGuard for FakeGuard {
    async fn check(&mut self, window: &str) -> Result<bool, DepError> {
        self.checks.fetch_add(1, Ordering::SeqCst);
        Ok(!self.words.iter().any(|w| window.contains(w.as_str())))
    }
}

#[tonic::async_trait]
impl SafetyClient for FakeSafety {
    async fn classify_input(&self, text: &str) -> Result<Option<String>, DepError> {
        if self.input_down.load(Ordering::SeqCst) {
            return Err(DepError::Unavailable);
        }
        Ok(self
            .words
            .iter()
            .any(|w| text.contains(w.as_str()))
            .then(|| "blocked_word".into()))
    }

    async fn open_output(&self) -> Result<Box<dyn OutputGuard>, DepError> {
        if self.output_down.load(Ordering::SeqCst) {
            return Err(DepError::Unavailable);
        }
        Ok(Box::new(FakeGuard {
            words: self.words.clone(),
            checks: self.output_checks.clone(),
        }))
    }
}

/// Plays back a scripted token sequence.
pub struct FakeInference {
    script: Result<Vec<u32>, DepError>,
    finish: FinishKind,
    cached: u32,
    delay: Duration,
    calls: AtomicUsize,
    emitted: Arc<AtomicUsize>,
    /// The stream was dropped before it finished (cancellation reached us).
    cancelled: Arc<AtomicBool>,
    requests: Mutex<Vec<InferRequest>>,
}

struct CancelFlag {
    cancelled: Arc<AtomicBool>,
    finished: bool,
}

impl Drop for CancelFlag {
    fn drop(&mut self) {
        if !self.finished {
            self.cancelled.store(true, Ordering::SeqCst);
        }
    }
}

impl FakeInference {
    pub fn tokens(ids: Vec<u32>) -> Self {
        Self {
            script: Ok(ids),
            finish: FinishKind::Stop,
            cached: 0,
            delay: Duration::ZERO,
            calls: AtomicUsize::new(0),
            emitted: Arc::new(AtomicUsize::new(0)),
            cancelled: Arc::new(AtomicBool::new(false)),
            requests: Mutex::new(Vec::new()),
        }
    }
    /// Emits the tokens of `text` (SmolLM2 tokenizer).
    pub fn text(text: &str) -> Self {
        Self::tokens(test_tokenizer().encode(text))
    }
    pub fn failing(e: DepError) -> Self {
        Self {
            script: Err(e),
            ..Self::tokens(Vec::new())
        }
    }
    pub fn with_cached(mut self, n: u32) -> Self {
        self.cached = n;
        self
    }
    pub fn with_finish(mut self, k: FinishKind) -> Self {
        self.finish = k;
        self
    }
    pub fn with_delay(mut self, d: Duration) -> Self {
        self.delay = d;
        self
    }
    pub fn calls(&self) -> usize {
        self.calls.load(Ordering::SeqCst)
    }
    pub fn emitted(&self) -> usize {
        self.emitted.load(Ordering::SeqCst)
    }
    pub fn script_len(&self) -> usize {
        self.script.as_ref().map_or(0, Vec::len)
    }
    pub fn cancelled(&self) -> bool {
        self.cancelled.load(Ordering::SeqCst)
    }
    pub fn requests(&self) -> Vec<InferRequest> {
        self.requests.lock().unwrap().clone()
    }
}

#[tonic::async_trait]
impl InferenceClient for FakeInference {
    async fn generate(&self, req: InferRequest) -> Result<InferStream, DepError> {
        self.calls.fetch_add(1, Ordering::SeqCst);
        let tokens = self.script.clone()?;
        let prompt_tokens = req.token_ids.len() as u32;
        self.requests.lock().unwrap().push(req);
        let (emitted, cancelled) = (self.emitted.clone(), self.cancelled.clone());
        let (finish, cached, delay) = (self.finish, self.cached, self.delay);
        Ok(async_stream::stream! {
            let mut flag = CancelFlag { cancelled, finished: false };
            let mut n = 0;
            for t in tokens {
                if !delay.is_zero() {
                    tokio::time::sleep(delay).await;
                }
                n += 1;
                emitted.fetch_add(1, Ordering::SeqCst);
                yield Ok(InferEvent::Token(t));
            }
            flag.finished = true;
            yield Ok(InferEvent::Finish { reason: finish, prompt_tokens, cached_tokens: cached, output_tokens: n });
        }
        .boxed())
    }
}

#[derive(Default)]
pub struct MemoryUsage {
    records: Mutex<Vec<UsageRecord>>,
}

impl MemoryUsage {
    pub fn records(&self) -> Vec<UsageRecord> {
        self.records.lock().unwrap().clone()
    }
}

impl UsageSink for MemoryUsage {
    fn record(&self, usage: UsageRecord) {
        self.records.lock().unwrap().push(usage);
    }
}
