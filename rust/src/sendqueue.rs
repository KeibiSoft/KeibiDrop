//! The paths of "Send with KeibiDrop", the app's half. Each path reaches the
//! running instance as its own `send <path>` message, and the collector joins
//! those within about a second into one Send dialog.

use std::path::Path;
use std::time::{Duration, Instant};

/// How long the collector waits after the last path before it hands the
/// batch to the dialog.
pub const JOIN_WINDOW: Duration = Duration::from_secs(1);

#[derive(Default)]
pub struct SendCollector {
    paths: Vec<String>,
    last: Option<Instant>,
}

impl SendCollector {
    /// Queues a path. A path already queued is kept once; a blank path is
    /// dropped. The path is kept as given: a file name may end in a space on
    /// macOS and Linux. Every push restarts the window.
    pub fn push(&mut self, path: &str, now: Instant) {
        if path.trim().is_empty() {
            return;
        }
        if !self.paths.iter().any(|p| p == path) {
            self.paths.push(path.to_string());
        }
        self.last = Some(now);
    }

    /// True when paths are queued and none arrived for a JOIN_WINDOW.
    pub fn due(&self, now: Instant) -> bool {
        match self.last {
            Some(last) if !self.paths.is_empty() => now.duration_since(last) >= JOIN_WINDOW,
            _ => false,
        }
    }

    /// The batch, in arrival order; the collector is empty afterwards.
    pub fn take(&mut self) -> Vec<String> {
        self.last = None;
        std::mem::take(&mut self.paths)
    }

    pub fn len(&self) -> usize {
        self.paths.len()
    }

    pub fn is_empty(&self) -> bool {
        self.paths.is_empty()
    }
}

/// The name a queued path shows in the dialog: its last component.
pub fn display_name(path: &str) -> String {
    Path::new(path)
        .file_name()
        .map(|n| n.to_string_lossy().to_string())
        .unwrap_or_else(|| path.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn paths_within_a_second_make_one_batch() {
        let t0 = Instant::now();
        let mut c = SendCollector::default();
        c.push("/tmp/a.txt", t0);
        c.push("/tmp/b.txt", t0 + Duration::from_millis(300));
        c.push("/tmp/a.txt", t0 + Duration::from_millis(600)); // Explorer sends it twice
        assert!(
            !c.due(t0 + Duration::from_millis(900)),
            "still inside the window"
        );
        assert!(c.due(t0 + Duration::from_millis(1600)));
        assert_eq!(c.take(), vec!["/tmp/a.txt", "/tmp/b.txt"]);
        assert!(c.is_empty());
        assert!(
            !c.due(t0 + Duration::from_secs(5)),
            "nothing queued, nothing due"
        );
    }

    #[test]
    fn a_late_path_restarts_the_window() {
        let t0 = Instant::now();
        let mut c = SendCollector::default();
        c.push("/tmp/a.txt", t0);
        c.push("/tmp/b.txt", t0 + Duration::from_millis(950));
        assert!(!c.due(t0 + Duration::from_millis(1200)));
        assert!(c.due(t0 + Duration::from_millis(1950)));
        assert_eq!(c.len(), 2);
    }

    #[test]
    fn names_are_the_last_component() {
        assert_eq!(display_name("/Users/bob/Pictures/trip.jpg"), "trip.jpg");
        assert_eq!(
            display_name(r"C:\Users\bob\trip.jpg"),
            if cfg!(windows) {
                "trip.jpg"
            } else {
                r"C:\Users\bob\trip.jpg"
            }
        );
        assert_eq!(display_name("plain"), "plain");
    }

    // A file name may end in a space on macOS and Linux: the batch keeps the
    // path as given, so the file the person picked is the file sent. A blank
    // path is still dropped.
    #[test]
    fn a_path_that_ends_in_a_space_stays_in_the_batch() {
        let t0 = Instant::now();
        let mut c = SendCollector::default();
        c.push("/home/u/notes ", t0);
        c.push("   ", t0);
        assert_eq!(c.take(), vec!["/home/u/notes ".to_string()]);
    }
}
