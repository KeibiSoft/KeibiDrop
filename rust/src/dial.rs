//! Whose connect the connect screen shows, from the press to the session or to
//! the reason why there is none.

/// The connect the engine runs for the screen: an answer to an invite, an
/// accepted request, auto connect. One that a press runs itself (room_action) is
/// not here: that press shows and ends it.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Dial {
    #[default]
    Idle,
    /// The answer to an invite is on its way. The engine says idle until it dials.
    Answering,
    Connecting,
    /// The screen has the session.
    Landed,
    /// The person pressed Cancel. The engine says that it connects until it has
    /// stopped, a few seconds at most; the screen is free at once and stays so.
    Cancelled,
}

/// What the connect screen does after a look at the engine.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Show {
    Same,
    Connecting,
    /// The session is up: go to its screen, once.
    Session,
    /// The connect is over and there is no session.
    Ended,
}

impl Dial {
    /// Takes the engine's state (KD_SessionStateLine). `connecting` is what the
    /// screen shows now, whoever started it.
    pub fn look(&mut self, engine: &str, connecting: bool) -> Show {
        let own_press = connecting && !matches!(self, Dial::Answering | Dial::Connecting);
        let (next, show) = match (engine, *self) {
            ("waiting_for_peer" | "connected", _) if own_press => (Dial::Idle, Show::Same),
            ("waiting_for_peer", Dial::Cancelled) => (Dial::Cancelled, Show::Same),
            ("waiting_for_peer", _) => (Dial::Connecting, Show::Connecting),
            ("connected", Dial::Landed) => (Dial::Landed, Show::Same),
            ("connected", _) => (Dial::Landed, Show::Session),
            (_, Dial::Answering) => (Dial::Answering, Show::Same),
            (_, Dial::Connecting) => (Dial::Idle, Show::Ended),
            _ => (Dial::Idle, Show::Same),
        };
        *self = next;
        show
    }

    /// Whether the words of a connect_status event say why a connect ended. While
    /// the engine connects they are progress, and a press shows its own reason.
    pub fn ends_with_words(&mut self, engine: &str, connecting: bool) -> bool {
        let own_press = connecting && !matches!(self, Dial::Answering | Dial::Connecting);
        if own_press || matches!(engine, "waiting_for_peer" | "connected") {
            return false;
        }
        *self = Dial::Idle;
        true
    }
}
