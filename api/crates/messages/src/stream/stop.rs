//! Stop sequences: hold back just enough text to catch a sequence that is
//! split across tokens.

pub struct StopOut {
    pub emit: String,
    pub matched: Option<String>,
}

pub struct StopMatcher {
    stops: Vec<String>,
    pending: String,
    /// Characters to keep back: one less than the longest stop sequence.
    hold: usize,
    done: bool,
}

impl StopMatcher {
    pub fn new(stops: Vec<String>) -> Self {
        let stops: Vec<String> = stops.into_iter().filter(|s| !s.is_empty()).collect();
        let hold = stops
            .iter()
            .map(|s| s.chars().count())
            .max()
            .map_or(0, |n| n - 1);
        Self {
            stops,
            pending: String::new(),
            hold,
            done: false,
        }
    }

    pub fn push(&mut self, text: &str) -> StopOut {
        if self.done {
            return StopOut {
                emit: String::new(),
                matched: None,
            };
        }
        self.pending.push_str(text);
        let hit = self
            .stops
            .iter()
            .filter_map(|s| self.pending.find(s.as_str()).map(|at| (at, s)))
            .min_by_key(|&(at, s)| (at, std::cmp::Reverse(s.len())));
        if let Some((at, s)) = hit {
            let matched = Some(s.clone());
            let emit = self.pending[..at].to_string();
            self.pending.clear();
            self.done = true;
            return StopOut { emit, matched };
        }
        let keep_from = if self.hold == 0 {
            self.pending.len()
        } else {
            self.pending
                .char_indices()
                .rev()
                .nth(self.hold - 1)
                .map_or(0, |(i, _)| i)
        };
        let emit = self.pending[..keep_from].to_string();
        self.pending.drain(..keep_from);
        StopOut {
            emit,
            matched: None,
        }
    }

    pub fn finish(self) -> String {
        if self.done {
            String::new()
        } else {
            self.pending
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stop_sequence_across_pushes() {
        let mut m = StopMatcher::new(vec!["END".into()]);
        let a = m.push("abcE");
        assert_eq!(a.matched, None);
        let b = m.push("ND tail");
        assert_eq!(format!("{}{}", a.emit, b.emit), "abc");
        assert_eq!(b.matched.as_deref(), Some("END"));
    }

    #[test]
    fn holds_back_only_needed_chars() {
        let mut m = StopMatcher::new(vec!["XYZ".into()]);
        assert_eq!(m.push("hello").emit, "hel");
        assert_eq!(m.finish(), "lo");
    }

    #[test]
    fn earliest_of_several_stops_wins() {
        let mut m = StopMatcher::new(vec!["two".into(), "one".into()]);
        let out = m.push("zero one two");
        assert_eq!(out.emit, "zero ");
        assert_eq!(out.matched.as_deref(), Some("one"));
    }

    #[test]
    fn no_stops_passes_through() {
        let mut m = StopMatcher::new(vec![]);
        assert_eq!(m.push("héllo").emit, "héllo");
        assert_eq!(m.finish(), "");
    }

    #[test]
    fn holds_back_on_char_boundaries() {
        let mut m = StopMatcher::new(vec!["ab".into()]);
        assert_eq!(m.push("xyệ").emit, "xy");
        assert_eq!(m.finish(), "ệ");
    }
}
