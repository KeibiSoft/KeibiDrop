//! What an Accept or a Decline answers. Every surface names it (notification,
//! tray, card), so an old button never answers what came after it.

/// A request by the code of the device that asked, or a file offer by its id.
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub enum Answer {
    Request(String),
    Offer(String),
}

/// The words for an answer to something that no longer waits.
pub const NOT_WAITING: &str = "This request is no longer waiting.";

impl Answer {
    /// The kind and the key, as a notification carries them.
    pub fn parts(&self) -> (&'static str, &str) {
        match self {
            Answer::Request(fp) => ("request", fp),
            Answer::Offer(id) => ("offer", id),
        }
    }

    /// The answer a notification carried; None for an unknown kind or an
    /// empty key.
    pub fn from_parts(kind: &str, key: &str) -> Option<Answer> {
        if key.is_empty() {
            return None;
        }
        match kind {
            "request" => Some(Answer::Request(key.to_string())),
            "offer" => Some(Answer::Offer(key.to_string())),
            _ => None,
        }
    }
}

/// One thing that waits for an answer, as the request card shows it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Waiting {
    pub what: Answer,
    pub title: String,
    pub body: String,
}

/// What the request card shows: what waits, oldest first by when the app first
/// saw it. A request set aside (the header X) stays hidden until it goes.
#[derive(Default)]
pub struct Queue {
    seen: Vec<Waiting>,
    set_aside: Option<Answer>,
}

impl Queue {
    /// Takes what waits now, oldest first, and returns what the card shows.
    pub fn update(&mut self, now: Vec<Waiting>) -> Option<Waiting> {
        self.seen.retain(|w| now.iter().any(|n| n.what == w.what));
        for n in now {
            match self.seen.iter_mut().find(|w| w.what == n.what) {
                Some(w) => *w = n,
                None => self.seen.push(n),
            }
        }
        if let Some(a) = &self.set_aside {
            if !self.seen.iter().any(|w| &w.what == a) {
                self.set_aside = None;
            }
        }
        self.seen
            .iter()
            .find(|w| Some(&w.what) != self.set_aside.as_ref())
            .cloned()
    }

    /// Hides `what` until it no longer waits; the next one shows.
    pub fn set_aside(&mut self, what: Answer) {
        self.set_aside = Some(what);
    }
}
