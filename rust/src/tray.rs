//! The menu-bar icon (macOS) or tray icon (Windows), so the app stays reachable
//! while its window is hidden. The menu lays out the engine's tray model, then
//! Open and Quit. Linux has no tray: GTK would burden every Linux build.

#![cfg(any(target_os = "macos", target_os = "windows"))]

use std::cell::RefCell;
use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use keibidrop_rust::answer::Answer;
use serde::Deserialize;
use tray_icon::menu::{Menu, MenuEvent, MenuId, MenuItem, PredefinedMenuItem};
use tray_icon::{Icon, TrayIcon, TrayIconBuilder};

pub struct Tray {
    // Dropping the icon removes it from the bar.
    icon: TrayIcon,
    // What each entry of the menu shown now does.
    actions: Arc<Mutex<HashMap<MenuId, Action>>>,
    shown: RefCell<Vec<Item>>,
    // The menu's entries, one per item shown (None for a separator), so a
    // line's text changes in place.
    entries: RefCell<Vec<Option<MenuItem>>>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Action {
    Open,
    Quit,
    /// Accept (true) or Decline what the entry names.
    Answer(Answer, bool),
}

/// The engine's tray model (pkg/logic/common/tray_model.go), from its JSON.
#[derive(Deserialize, Default, Debug, Clone, PartialEq)]
pub struct Model {
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub activity: String,
    #[serde(default)]
    pub offer: Option<Offer>,
    #[serde(default)]
    pub requests: Vec<Request>,
}

#[derive(Deserialize, Debug, Clone, PartialEq)]
pub struct Offer {
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub line: String,
    #[serde(default)]
    pub waiting: bool,
}

#[derive(Deserialize, Debug, Clone, PartialEq)]
pub struct Request {
    #[serde(default)]
    pub fingerprint: String,
    #[serde(default)]
    pub line: String,
    #[serde(default)]
    pub their_words: String,
    #[serde(default)]
    pub own_words: String,
}

/// One line of the menu: text, a separator, or an entry that acts.
#[derive(Debug, Clone, PartialEq)]
pub enum Item {
    Text(String),
    Separator,
    Button(String, Action),
}

/// Reads the engine's JSON; an answer that does not parse shows the plain menu.
pub fn parse(json: &str) -> Model {
    serde_json::from_str(json).unwrap_or_default()
}

/// The menu for a model, top to bottom. A device that asks is answered here
/// only with both devices' four words on screen, as every pairing answer must.
pub fn items(m: &Model) -> Vec<Item> {
    let status = if m.status.is_empty() {
        "Not connected".to_string()
    } else {
        m.status.clone()
    };
    let mut out = vec![Item::Text(status)];
    if !m.activity.is_empty() {
        out.push(Item::Text(m.activity.clone()));
    }
    if let Some(o) = &m.offer {
        out.push(Item::Separator);
        out.push(Item::Text(o.line.clone()));
        if o.waiting && !o.id.is_empty() {
            let what = Answer::Offer(o.id.clone());
            out.push(Item::Button(
                "Accept".to_string(),
                Action::Answer(what.clone(), true),
            ));
            out.push(Item::Button(
                "Decline".to_string(),
                Action::Answer(what, false),
            ));
        }
    }
    for r in &m.requests {
        out.push(Item::Separator);
        out.push(Item::Text(r.line.clone()));
        if !r.their_words.is_empty() {
            out.push(Item::Text(format!("Its words: {}", r.their_words)));
        }
        if !r.own_words.is_empty() {
            out.push(Item::Text(format!("Your words: {}", r.own_words)));
        }
        if !r.fingerprint.is_empty() {
            let what = Answer::Request(r.fingerprint.clone());
            out.push(Item::Button(
                "Accept".to_string(),
                Action::Answer(what.clone(), true),
            ));
            out.push(Item::Button(
                "Decline".to_string(),
                Action::Answer(what, false),
            ));
        }
    }
    out.push(Item::Separator);
    out.push(Item::Button("Open KeibiDrop".to_string(), Action::Open));
    out.push(Item::Separator);
    out.push(Item::Button("Quit KeibiDrop".to_string(), Action::Quit));
    out
}

/// What a new model changes in the shown menu: `Some` with the lines to rewrite
/// in place when the entries stay the same, `None` to rebuild. In place keeps
/// each entry's id, so a click on a moment-old menu still lands.
fn retext(shown: &[Item], next: &[Item]) -> Option<Vec<(usize, String)>> {
    if shown.len() != next.len() {
        return None;
    }
    let mut lines = Vec::new();
    for (i, (a, b)) in shown.iter().zip(next).enumerate() {
        match (a, b) {
            (Item::Text(x), Item::Text(y)) => {
                if x != y {
                    lines.push((i, y.clone()));
                }
            }
            (Item::Separator, Item::Separator) => {}
            (Item::Button(x, p), Item::Button(y, q)) if x == y && p == q => {}
            _ => return None,
        }
    }
    Some(lines)
}

/// Builds a menu from items, records what each entry does, and returns the
/// entries in item order (None for a separator).
fn menu_for(
    items: &[Item],
    actions: &mut HashMap<MenuId, Action>,
) -> Option<(Menu, Vec<Option<MenuItem>>)> {
    let menu = Menu::new();
    let mut entries = Vec::with_capacity(items.len());
    for it in items {
        match it {
            Item::Text(t) => {
                let line = MenuItem::new(t, false, None);
                menu.append(&line).ok()?;
                entries.push(Some(line));
            }
            Item::Separator => {
                menu.append(&PredefinedMenuItem::separator()).ok()?;
                entries.push(None);
            }
            Item::Button(t, a) => {
                let entry = MenuItem::new(t, true, None);
                actions.insert(entry.id().clone(), a.clone());
                menu.append(&entry).ok()?;
                entries.push(Some(entry));
            }
        }
    }
    Some((menu, entries))
}

/// Builds the icon. Call it on the main thread once the event loop runs
/// (macOS shows nothing for an icon made before). `act` is called from the
/// menu's own context, so it hands its work to the UI thread.
pub fn build(act: impl Fn(Action) + Send + Sync + 'static) -> Option<Tray> {
    let first = items(&Model::default());
    let mut map = HashMap::new();
    let (menu, entries) = menu_for(&first, &mut map)?;
    let actions = Arc::new(Mutex::new(map));
    let act = Arc::new(act);
    let act_menu = act.clone();
    let lookup = actions.clone();
    MenuEvent::set_event_handler(Some(move |e: MenuEvent| {
        let action = lookup.lock().ok().and_then(|m| m.get(&e.id).cloned());
        if let Some(a) = action {
            act_menu(a);
        }
    }));
    // Windows: a left click opens the window, the menu sits on the right
    // button.
    #[cfg(target_os = "windows")]
    tray_icon::TrayIconEvent::set_event_handler(Some(move |e: tray_icon::TrayIconEvent| {
        if let tray_icon::TrayIconEvent::Click {
            button: tray_icon::MouseButton::Left,
            button_state: tray_icon::MouseButtonState::Up,
            ..
        } = e
        {
            act(Action::Open);
        }
    }));
    let builder = TrayIconBuilder::new()
        .with_menu(Box::new(menu))
        .with_tooltip("KeibiDrop")
        .with_icon(icon()?);
    #[cfg(target_os = "windows")]
    let builder = builder.with_menu_on_left_click(false);
    let icon = builder.build().ok()?;
    Some(Tray {
        icon,
        actions,
        shown: RefCell::new(first),
        entries: RefCell::new(entries),
    })
}

impl Tray {
    /// Shows the engine's model (KD_TrayModel's JSON). A line whose text
    /// changed is rewritten in place; the menu is built again only when its
    /// entries change (a line comes or goes, another device asks).
    pub fn show(&self, json: &str) {
        let next = items(&parse(json));
        let plan = retext(&self.shown.borrow(), &next);
        if let Some(lines) = plan {
            let entries = self.entries.borrow();
            for (i, text) in lines {
                if let Some(Some(entry)) = entries.get(i) {
                    entry.set_text(text);
                }
            }
            drop(entries);
            *self.shown.borrow_mut() = next;
            return;
        }
        let mut map = HashMap::new();
        if let Some((menu, entries)) = menu_for(&next, &mut map) {
            self.icon.set_menu(Some(Box::new(menu)));
            if let Ok(mut m) = self.actions.lock() {
                *m = map;
            }
            *self.entries.borrow_mut() = entries;
            *self.shown.borrow_mut() = next;
        }
    }
}

// The app icon, 36 px: macOS draws it 18 pt tall (twice that on a Retina
// bar), Windows takes what it gets. A monochrome template for the macOS bar
// is a design asset to come.
fn icon() -> Option<Icon> {
    let img = image::load_from_memory(include_bytes!("../assets/icon-256.png")).ok()?;
    let img = img
        .resize(36, 36, image::imageops::FilterType::Lanczos3)
        .to_rgba8();
    let (w, h) = img.dimensions();
    Icon::from_rgba(img.into_raw(), w, h).ok()
}

#[cfg(test)]
mod tests {
    use super::*;

    // A new speed rewrites one line and keeps every entry, so a menu open while
    // bytes move keeps a working Accept; entries that come, go or act on
    // another device build the menu again.
    #[test]
    fn a_new_speed_rewrites_its_line_and_keeps_the_entries() {
        let offer =
            r#""offer":{"id":"o1","line":"Alice is sending 3 files (2.1 GB)","waiting":true}"#;
        let at = |speed: &str| {
            items(&parse(&format!(
                r#"{{"status":"Connected","activity":"Receiving {speed}",{offer}}}"#
            )))
        };
        let (one, two) = (at("1.0 MB/s"), at("2.0 MB/s"));
        assert_eq!(retext(&one, &one), Some(vec![]), "nothing changed");
        assert_eq!(
            retext(&one, &two),
            Some(vec![(1, "Receiving 2.0 MB/s".to_string())]),
            "only the speed line is rewritten"
        );
        let still = items(&parse(&format!(r#"{{"status":"Connected",{offer}}}"#)));
        assert_eq!(retext(&two, &still), None, "the speed line went away");
        let asks = |fp: &str| {
            items(&parse(&format!(
                r#"{{"status":"Connected","requests":[{{"fingerprint":"{fp}","line":"Laptop wants to connect","their_words":"a b c d","own_words":"e f g h"}}]}}"#
            )))
        };
        assert_eq!(
            retext(&asks("f1"), &asks("f2")),
            None,
            "Accept for another device is another entry"
        );
    }

    #[test]
    fn the_plain_menu_shows_the_status_open_and_quit() {
        assert_eq!(
            items(&Model::default()),
            vec![
                Item::Text("Not connected".into()),
                Item::Separator,
                Item::Button("Open KeibiDrop".into(), Action::Open),
                Item::Separator,
                Item::Button("Quit KeibiDrop".into(), Action::Quit),
            ]
        );
    }

    #[test]
    fn a_waiting_send_has_accept_and_decline_and_progress_has_none() {
        let m = parse(
            r#"{"status":"Connected","activity":"Receiving 12.3 MB/s","offer":{"id":"o1","line":"Alice is sending 3 files (2.1 GB)","waiting":true}}"#,
        );
        let it = items(&m);
        assert!(it.contains(&Item::Text("Receiving 12.3 MB/s".into())));
        assert!(it.contains(&Item::Text("Alice is sending 3 files (2.1 GB)".into())));
        let o1 = Answer::Offer("o1".into());
        assert!(it.contains(&Item::Button(
            "Accept".into(),
            Action::Answer(o1.clone(), true)
        )));
        assert!(it.contains(&Item::Button("Decline".into(), Action::Answer(o1, false))));
        let pulling = items(&parse(
            r#"{"status":"Connected","offer":{"id":"o1","line":"Receiving 2 of 3 files from Alice","waiting":false}}"#,
        ));
        assert!(pulling.contains(&Item::Text("Receiving 2 of 3 files from Alice".into())));
        assert!(!pulling
            .iter()
            .any(|i| matches!(i, Item::Button(_, Action::Answer(..)))));
    }

    #[test]
    fn a_request_shows_both_devices_words_and_is_answered_here() {
        let it = items(&parse(
            r#"{"status":"Not connected","requests":[{"fingerprint":"f1","line":"Laptop wants to connect","their_words":"apple river stone lamp","own_words":"cloud tiger mint road"}]}"#,
        ));
        let line = it
            .iter()
            .position(|i| *i == Item::Text("Laptop wants to connect".into()))
            .unwrap();
        let accept = it
            .iter()
            .position(|i| {
                *i == Item::Button(
                    "Accept".into(),
                    Action::Answer(Answer::Request("f1".into()), true),
                )
            })
            .unwrap();
        let theirs = it
            .iter()
            .position(|i| *i == Item::Text("Its words: apple river stone lamp".into()))
            .unwrap();
        let ours = it
            .iter()
            .position(|i| *i == Item::Text("Your words: cloud tiger mint road".into()))
            .unwrap();
        assert!(
            line < theirs && theirs < accept && ours < accept,
            "both devices' words show before Accept: {it:?}"
        );
        assert!(it.contains(&Item::Button(
            "Decline".into(),
            Action::Answer(Answer::Request("f1".into()), false)
        )));
    }

    #[test]
    fn an_answer_that_does_not_parse_shows_the_plain_menu() {
        assert_eq!(parse("not json"), Model::default());
    }
}
