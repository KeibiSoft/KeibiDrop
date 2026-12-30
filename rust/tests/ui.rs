// Headless UI tests: real ui.slint, no engine, no window, no network.
// Elements are found by accessible label and driven by their default
// action, the same surface a screen reader uses.
// Run: make test-ui   (cargo test --test ui -- --test-threads=1)

use i_slint_backend_testing::ElementHandle;
use keibidrop_rust::MainWindow;
use slint::ComponentHandle;
use std::cell::{Cell, RefCell};
use std::rc::Rc;

const WIN_W: u32 = 1144;
const WIN_H: u32 = 729; // Figma frames are 1144x729

fn app() -> MainWindow {
    i_slint_backend_testing::init_no_event_loop();
    let app = MainWindow::new().unwrap();
    app.window()
        .set_size(slint::PhysicalSize::new(WIN_W, WIN_H));
    app
}

// The one element with this label. Panics when missing or ambiguous.
fn one(app: &MainWindow, label: &str) -> ElementHandle {
    let mut it = ElementHandle::find_by_accessible_label(app, label);
    let first = it
        .next()
        .unwrap_or_else(|| panic!("no element labeled {:?}", label));
    assert!(
        it.next().is_none(),
        "more than one element labeled {:?}",
        label
    );
    first
}

// The one checkbox with this label; skips the row's plain-text twin.
fn toggle(app: &MainWindow, label: &str) -> ElementHandle {
    ElementHandle::find_by_accessible_label(app, label)
        .find(|e| e.accessible_checked().is_some())
        .unwrap_or_else(|| panic!("no toggle labeled {:?}", label))
}

fn press_enter(app: &MainWindow) {
    let enter: slint::SharedString = slint::platform::Key::Return.into();
    app.window().dispatch_event(WindowEvent::KeyPressed {
        text: enter.clone(),
    });
    app.window()
        .dispatch_event(WindowEvent::KeyReleased { text: enter });
}

fn assert_on_screen(el: &ElementHandle, what: &str) {
    let pos = el.absolute_position();
    let size = el.size();
    assert!(size.height > 0.0, "{} has zero height", what);
    assert!(
        pos.y >= 0.0,
        "{} starts above the window: y={}",
        what,
        pos.y
    );
    assert!(
        pos.y + size.height <= WIN_H as f32,
        "{} ends below the window: y={} h={}",
        what,
        pos.y,
        size.height
    );
}

#[test]
fn menu_opens_settings() {
    let app = app();
    assert!(!app.get_settings_visible());
    one(&app, "Menu").invoke_accessible_default_action();
    one(&app, "Open settings").invoke_accessible_default_action();
    assert!(app.get_settings_visible(), "menu did not open settings");
    assert!(!app.get_menu_open(), "menu stayed open over settings");
}

#[test]
fn settings_bottom_rows_reachable_at_default_size() {
    let app = app();
    app.set_settings_visible(true);
    assert_on_screen(&one(&app, "Buy relay credit"), "buy button");
    assert_on_screen(&one(&app, "Edit config file"), "edit-config button");
    // Advanced settings open below them; the wheel brings their last row up.
    open_advanced(&app);
    assert_on_screen(&one(&app, "Reset to defaults"), "reset button");
}

// Opens Advanced settings (closed each time the card opens) and scrolls to
// its end.
fn open_advanced(app: &MainWindow) {
    scroll_settings_to_end(app);
    one(app, "Advanced settings").invoke_accessible_default_action();
    scroll_settings_to_end(app);
}

#[test]
fn advanced_settings_stay_closed_until_asked() {
    let app = app();
    app.set_settings_visible(true);
    scroll_settings_to_end(&app);
    let strict = || {
        ElementHandle::find_by_accessible_label(&app, "Direct connections only")
            .find(|e| e.accessible_checked().is_some())
    };
    assert!(strict().is_none(), "advanced settings open without a click");
    one(&app, "Advanced settings").invoke_accessible_default_action();
    scroll_settings_to_end(&app);
    assert!(strict().is_some(), "Advanced settings did not open");

    // Closing the card closes them again.
    app.set_settings_visible(false);
    assert!(
        ElementHandle::find_by_accessible_label(&app, "Edit config file")
            .next()
            .is_none(),
        "the card stayed after closing"
    );
    app.set_settings_visible(true);
    scroll_settings_to_end(&app);
    assert!(
        strict().is_none(),
        "advanced settings stayed open across a reopen"
    );
}

// The wheel over the Settings card, as far down as it goes.
fn scroll_settings_to_end(app: &MainWindow) {
    app.window().dispatch_event(WindowEvent::PointerScrolled {
        position: slint::LogicalPosition::new(WIN_W as f32 / 2.0, WIN_H as f32 / 2.0),
        delta_x: 0.0,
        delta_y: -2000.0,
    });
}

// The number field with this label; skips the name beside it.
fn number_field(app: &MainWindow, label: &str) -> ElementHandle {
    ElementHandle::find_by_accessible_label(app, label)
        .find(|e| e.accessible_value().is_some())
        .unwrap_or_else(|| panic!("no number field labeled {:?}", label))
}

fn record_settings(app: &MainWindow) -> Rc<RefCell<Vec<(String, String)>>> {
    let sent = Rc::new(RefCell::new(Vec::<(String, String)>::new()));
    let seen = sent.clone();
    app.on_setting_changed(move |k, v| seen.borrow_mut().push((k.to_string(), v.to_string())));
    sent
}

#[test]
fn settings_switches_send_their_config_keys() {
    let app = app();
    app.set_settings_visible(true);
    open_advanced(&app);
    let sent = record_settings(&app);
    for (label, key, value) in [
        ("Direct connections only", "strict_mode", "true"),
        ("Check for updates", "update_check", "false"),
        (
            "Fetch every opened file in full",
            "prefetch_on_open",
            "true",
        ),
        ("Check files at each open (Mac)", "live_collab", "true"),
        (
            "Share the whole save folder",
            "scan_shared_on_start",
            "true",
        ),
    ] {
        toggle(&app, label).invoke_accessible_default_action();
        assert_eq!(
            sent.borrow().last(),
            Some(&(key.to_string(), value.to_string())),
            "{}",
            label
        );
    }
}

#[test]
fn settings_number_sends_its_value_on_enter() {
    let app = app();
    app.set_settings_visible(true);
    open_advanced(&app);
    let sent = record_settings(&app);
    let field = number_field(&app, "Read ahead (MB)");
    field.set_accessible_value("128");
    let at = centre(&field);
    press(&app, at);
    release(&app, at);
    press_enter(&app);
    assert_eq!(
        sent.borrow().last(),
        Some(&("read_ahead_window_mb".to_string(), "128".to_string()))
    );
}

#[test]
fn settings_reset_fires_settings_reset() {
    let app = app();
    app.set_settings_visible(true);
    open_advanced(&app);
    let fired = Rc::new(Cell::new(false));
    let f = fired.clone();
    app.on_settings_reset(move || f.set(true));
    one(&app, "Reset to defaults").invoke_accessible_default_action();
    assert!(fired.get(), "reset did not fire settings_reset");
}

// Hovering a setting's name shows when to use it; leaving it hides it again.
#[test]
fn settings_name_explains_itself_on_hover() {
    let app = app();
    app.set_settings_visible(true);
    open_advanced(&app);
    let switch = toggle(&app, "Direct connections only");
    let tip = switch
        .accessible_description()
        .expect("the switch carries its explanation")
        .to_string();
    let shown = || ElementHandle::find_by_accessible_label(&app, &tip).next();
    assert!(shown().is_none(), "explanation shown before the hover");

    // The name starts 48px right of the switch.
    let p = switch.absolute_position();
    let over_name = slint::LogicalPosition::new(p.x + 60.0, p.y + switch.size().height / 2.0);
    app.window().dispatch_event(WindowEvent::PointerMoved {
        position: over_name,
    });
    assert_on_screen(&shown().expect("no explanation on hover"), "explanation");

    app.window().dispatch_event(WindowEvent::PointerMoved {
        position: slint::LogicalPosition::new(5.0, 5.0),
    });
    assert!(
        shown().is_none(),
        "explanation stayed after the pointer left"
    );
}

#[test]
fn settings_toggles_fire_their_callbacks() {
    let app = app();
    app.set_settings_visible(true);

    let fired = Rc::new(Cell::new(None::<bool>));
    let f = fired.clone();
    app.on_share_read_only_toggled(move |v| f.set(Some(v)));
    toggle(&app, "Share is read only").invoke_accessible_default_action();
    assert_eq!(fired.get(), Some(true), "share toggle callback");
    assert!(app.get_cfg_share_read_only(), "share toggle state");

    let f = fired.clone();
    app.on_mount_read_only_toggled(move |v| f.set(Some(v)));
    fired.set(None);
    toggle(&app, "Teleport Folder is read only").invoke_accessible_default_action();
    assert_eq!(fired.get(), Some(true), "mount toggle callback");
    assert!(app.get_cfg_mount_read_only(), "mount toggle state");

    let f = fired.clone();
    app.on_preserve_metadata_toggled(move |v| f.set(Some(v)));
    fired.set(None);
    toggle(&app, "Keep original timestamps").invoke_accessible_default_action();
    assert_eq!(fired.get(), Some(true), "metadata toggle callback");
    assert!(app.get_cfg_preserve_metadata(), "metadata toggle state");
}

#[test]
fn toggle_invoked_twice_round_trips() {
    let app = app();
    app.set_settings_visible(true);
    let el = toggle(&app, "Share is read only");
    el.invoke_accessible_default_action();
    el.invoke_accessible_default_action();
    assert!(!app.get_cfg_share_read_only(), "toggle did not round-trip");
}

#[test]
fn edit_config_button_fires_open_config() {
    let app = app();
    app.set_settings_visible(true);
    scroll_settings_to_end(&app);
    let fired = Rc::new(Cell::new(false));
    let f = fired.clone();
    app.on_open_config(move || f.set(true));
    one(&app, "Edit config file").invoke_accessible_default_action();
    assert!(fired.get(), "edit-config did not fire open_config");
}

#[test]
fn update_notice_only_when_a_version_is_set() {
    let app = app();
    assert_eq!(
        ElementHandle::find_by_accessible_label(&app, "Update notice").count(),
        0,
        "notice shown with no update"
    );
    app.set_update_available("9.9.9".into());
    let fired = Rc::new(Cell::new(false));
    let f = fired.clone();
    app.on_open_update_page(move || f.set(true));
    let notice = one(&app, "Update notice");
    assert_on_screen(&notice, "update notice");
    notice.invoke_accessible_default_action();
    assert!(fired.get(), "notice click did not fire open_update_page");
}

// The update offer is a button on the version text's line, its left edge
// under the logo's: the two ends of the box's bottom edge.
#[test]
fn update_notice_sits_on_the_version_line_under_the_logo() {
    let app = app();
    app.set_version_text("0.5.0 (test)".into());
    app.set_update_available("9.9.9".into());
    let (notice, version, logo) = (
        one(&app, "Update notice"),
        one(&app, "0.5.0 (test)"),
        one(&app, "KEIBIDROP"),
    );
    let mid = |e: &ElementHandle| e.absolute_position().y + e.size().height / 2.0;
    assert!(
        (mid(&notice) - mid(&version)).abs() < 0.01,
        "the update offer's centre {} is off the version line {}",
        mid(&notice),
        mid(&version)
    );
    assert!(
        (notice.absolute_position().x - logo.absolute_position().x).abs() < 0.01,
        "the update offer starts at {}, the logo at {}",
        notice.absolute_position().x,
        logo.absolute_position().x
    );
}

// Every help card says under its title what the screen is for: how to
// connect, the files screen, Teleport.
#[test]
fn help_has_a_subtitle_on_every_screen() {
    let app = app();
    app.set_help_visible(true);
    for (screen, line) in [
        (0, "Exchange fingerprints to establish a secure connection"),
        (
            1,
            "Send files to your friend and save the ones they send you",
        ),
        (
            2,
            "Open shared files instantly from one folder on both computers",
        ),
    ] {
        app.set_current_screen(screen);
        assert_on_screen(&one(&app, line), line);
    }
}

// The contacts box fits one or two contacts, holds three, and scrolls past
// three at the size of three.
#[test]
fn contacts_box_fits_up_to_three_rows() {
    let app = app();
    let contact = |i: usize| keibidrop_rust::ContactInfo {
        name: format!("Friend {i}").into(),
        fingerprint: "XXXX-XXXX-XXXX-XXXX".into(),
        online: false,
        auto_connect: false,
    };
    let mut heights = Vec::new();
    for n in 1..=5 {
        let list: Vec<_> = (0..n).map(contact).collect();
        app.set_contacts(slint::ModelRc::new(slint::VecModel::from(list)));
        heights.push(one(&app, "Contacts list").size().height);
    }
    let pitch = 34.15;
    assert!(
        (heights[2] - 111.0).abs() < 0.01,
        "three rows: {} (her box is 111)",
        heights[2]
    );
    assert!(
        (heights[2] - heights[1] - pitch).abs() < 0.01,
        "two rows: {}",
        heights[1]
    );
    assert!(
        (heights[1] - heights[0] - pitch).abs() < 0.01,
        "one row: {}",
        heights[0]
    );
    assert!(
        (heights[3] - heights[2]).abs() < 0.01 && (heights[4] - heights[2]).abs() < 0.01,
        "past three the box keeps the size of three: {:?}",
        heights
    );
}

#[test]
fn help_report_button_opens_feedback() {
    let app = app();
    app.set_help_visible(true);
    one(&app, "Question?").invoke_accessible_default_action();
    assert!(app.get_feedback_visible(), "feedback overlay did not open");
    assert!(!app.get_help_visible(), "help panel stayed open");
}

#[test]
fn feedback_send_passes_message_and_contact() {
    let app = app();
    app.set_feedback_visible(true);
    app.set_feedback_message("the mount hangs".into());
    app.set_feedback_contact("a@b.co".into());
    let got = Rc::new(RefCell::new(None::<(String, String)>));
    let g = got.clone();
    app.on_send_feedback(move |m, c, _rating, _logs| {
        *g.borrow_mut() = Some((m.to_string(), c.to_string()));
    });
    one(&app, "Send").invoke_accessible_default_action();
    assert_eq!(
        got.borrow().clone(),
        Some(("the mount hangs".to_string(), "a@b.co".to_string())),
        "send callback did not get the typed values"
    );
}

#[test]
fn feedback_send_disabled_on_empty_message() {
    let app = app();
    app.set_feedback_visible(true);
    let fired = Rc::new(Cell::new(false));
    let f = fired.clone();
    app.on_send_feedback(move |_, _, _, _| f.set(true));
    one(&app, "Send").invoke_accessible_default_action();
    assert!(!fired.get(), "send fired with an empty message");
}

// Logs go with a report only when the person switches them on.
#[test]
fn include_logs_goes_only_when_switched_on() {
    let app = app();
    app.set_feedback_visible(true);
    app.set_feedback_message("it hangs".into());
    let got = Rc::new(RefCell::new(Vec::<bool>::new()));
    let g = got.clone();
    app.on_send_feedback(move |_, _, _, logs| g.borrow_mut().push(logs));
    one(&app, "Send").invoke_accessible_default_action();
    toggle(&app, "Include logs").invoke_accessible_default_action();
    one(&app, "Send").invoke_accessible_default_action();
    assert_eq!(got.borrow().as_slice(), [false, true]);
}

// Save log is gone from the menus: logs ride with Report problem instead.
#[test]
fn no_menu_offers_save_log() {
    let app = app();
    for screen in 0..4 {
        app.set_current_screen(screen);
        app.set_menu_open(true);
        assert_eq!(
            ElementHandle::find_by_accessible_label(&app, "Save log").count(),
            0,
            "screen {}",
            screen
        );
    }
}

#[test]
fn feedback_cancel_closes() {
    let app = app();
    app.set_feedback_visible(true);
    one(&app, "Cancel").invoke_accessible_default_action();
    assert!(!app.get_feedback_visible(), "cancel did not close feedback");
}

#[test]
fn fuse_offer_buttons_fire_accept_and_decline() {
    let app = app();
    app.set_fuse_offer_visible(true);
    app.set_fuse_offer_action("Turn on".into());

    let declined = Rc::new(Cell::new(false));
    let d = declined.clone();
    app.on_fuse_offer_declined(move || d.set(true));
    one(&app, "Not now").invoke_accessible_default_action();
    assert!(declined.get(), "Not now did not fire declined");

    let accepted = Rc::new(Cell::new(false));
    let a = accepted.clone();
    app.on_fuse_offer_accepted(move || a.set(true));
    one(&app, "Turn on").invoke_accessible_default_action();
    assert!(accepted.get(), "action button did not fire accepted");
}

#[test]
fn invite_link_button_fires_and_fits_the_window() {
    let app = app();
    app.set_new_view(false); // the old view's Invite link button
    let fired = Rc::new(Cell::new(false));
    let f = fired.clone();
    app.on_copy_invite_link(move || f.set(true));
    let btn = one(&app, "Copy invite link");
    assert_on_screen(&btn, "invite link button");
    btn.invoke_accessible_default_action();
    assert!(fired.get(), "invite button did not fire copy_invite_link");
}

// The connect screen is absolutely positioned, so a new element can land on
// top of an existing one and no test would notice. The first placement of this
// button covered the contacts panel, which starts at y=546 (Figma NEW 2.0).
#[test]
fn invite_link_button_clears_the_contacts_panel() {
    const CONTACTS_TOP: f32 = 546.0;
    let app = app();
    app.set_new_view(false); // the old view's Invite link button
    let btn = one(&app, "Copy invite link");
    let bottom = btn.absolute_position().y + btn.size().height;
    assert!(
        bottom <= CONTACTS_TOP,
        "invite button ends at y={} and covers the contacts panel at y={}",
        bottom,
        CONTACTS_TOP
    );

    let copy = one(&app, "Copy my code");
    let a = (btn.absolute_position(), btn.size());
    let b = (copy.absolute_position(), copy.size());
    let overlap = a.0.x < b.0.x + b.1.width
        && b.0.x < a.0.x + a.1.width
        && a.0.y < b.0.y + b.1.height
        && b.0.y < a.0.y + a.1.height;
    assert!(!overlap, "the two copy actions overlap each other");
}

// Caught in the cold install test of 2026-09-15: the button stopped short of
// the input above it, which reads as a misaligned control. Card 2's content
// row runs to x=744.35 in Figma NEW 2.0, the right edge of her field.
#[test]
fn invite_button_ends_at_the_card_content_edge() {
    const CONTENT_RIGHT: f32 = 744.35;
    let app = app();
    app.set_new_view(false); // the old view's Invite link button
    let btn = one(&app, "Copy invite link");
    let right = btn.absolute_position().x + btn.size().width;
    assert!(
        (right - CONTENT_RIGHT).abs() < 1.0,
        "invite button ends at x={}, the card content edge is x={}",
        right,
        CONTENT_RIGHT
    );
}

#[test]
fn invite_link_button_hidden_in_local_mode() {
    let app = app();
    app.set_local_mode(true);
    assert_eq!(
        ElementHandle::find_by_accessible_label(&app, "Copy invite link").count(),
        0,
        "invite link offered on the LAN path, where no code is needed"
    );
}

// Local mode (Figma 273:1324): every nearby device is a row that connects to
// that device and no other.
#[test]
fn a_nearby_device_row_connects_to_that_device() {
    let app = app();
    let picked = Rc::new(Cell::new(-1));
    let p = picked.clone();
    app.on_discovery_peer_selected(move |i| p.set(i));
    app.set_local_mode(true);
    app.set_discovery_name("Sneaky Robin".into());
    let peer = |name: &str| keibidrop_rust::DiscoveredPeer {
        name: name.into(),
        addr: "fe80::1".into(),
    };
    app.set_discovered_peers(slint::ModelRc::new(slint::VecModel::from(vec![
        peer("Gibbi Radish"),
        peer("Pale Heron"),
    ])));
    let row = one(&app, "Connect to Pale Heron");
    assert_on_screen(&row, "the second nearby device");
    row.invoke_accessible_default_action();
    assert_eq!(picked.get(), 1, "the row connected to another device");
}

#[test]
fn connect_takes_a_typed_code_without_add() {
    let app = app();
    app.set_new_view(false); // the old view's cards
    let fired = Rc::new(Cell::new(false));
    let f = fired.clone();
    app.on_connect_pressed(move || f.set(true));

    // Nothing typed and nothing added: Connect stays inert.
    one(&app, "Connect").invoke_accessible_default_action();
    assert!(!fired.get(), "Connect fired with no code at all");

    // Typed but not added through the Add button: Connect still works.
    app.set_peer_code("a-code-from-a-chat".into());
    one(&app, "Connect").invoke_accessible_default_action();
    assert!(fired.get(), "Connect ignored a typed code");
}

// The engine's own sentence for a refused code shows under the field, in place
// of the stock line.
#[test]
fn a_bad_code_shows_the_engines_sentence() {
    let app = app();
    app.set_new_view(false); // the old view's cards
    let sentence = "No invite matches this code. A code lasts ten minutes; check the characters or ask your friend for a new one.";
    app.set_peer_code_error(true);
    app.set_peer_code_hint(sentence.into());
    assert_eq!(
        ElementHandle::find_by_accessible_label(&app, sentence).count(),
        1,
        "the engine's sentence is not on the connect screen"
    );
    app.set_peer_code_hint("".into());
    assert_eq!(
        ElementHandle::find_by_accessible_label(
            &app,
            "Invalid code. Check that you copied the full code from your friend."
        )
        .count(),
        1,
        "the stock line did not come back"
    );
}

// Start at login is a switch in Settings, off by default.
#[test]
fn start_at_login_switch_fires_its_callback() {
    let app = app();
    app.set_settings_visible(true);
    let fired = Rc::new(Cell::new(None::<bool>));
    let f = fired.clone();
    app.on_login_item_toggled(move |v| f.set(Some(v)));
    assert!(!app.get_cfg_login_item(), "start at login is on by default");
    let el = toggle(&app, "Start at login");
    assert_on_screen(&el, "start at login switch");
    el.invoke_accessible_default_action();
    assert_eq!(fired.get(), Some(true), "login item callback");
    assert!(app.get_cfg_login_item(), "login item state");
}

#[test]
fn waiting_line_names_what_is_missing() {
    let app = app();
    app.set_new_view(false); // the old view's cards
    let waiting = "Waiting for the other side. They need your code too.";
    assert_eq!(
        ElementHandle::find_by_accessible_label(&app, waiting).count(),
        0,
        "waiting line shown before connecting"
    );
    app.set_room_action(1);
    assert_eq!(
        ElementHandle::find_by_accessible_label(&app, waiting).count(),
        1,
        "no waiting line while connecting"
    );
}

// ---------------------------------------------------------------------------
// Direct transfer (no FUSE): two peers connect for the first time, one file
// from the peer is on the card, the person clicks Save. The card's button has
// no accessible label, so it is driven the way a mouse drives it: pointer
// press and release at its centre. save_file is the boundary the Rust side
// owns (main.rs on_save_file marks the download and calls the engine in a
// thread). The card itself changes only when the file watcher thread rebuilds
// the list model, which it does every 500 ms (main.rs start_file_watcher).

use slint::platform::{PointerEventButton, WindowEvent};

fn remote_file(name: &str) -> keibidrop_rust::FileInfo {
    keibidrop_rust::FileInfo {
        name: name.into(),
        label: name.rsplit('/').next().unwrap_or(name).into(),
        size_bytes: 160_423,
        downloading: false,
        uploading: false,
        progress: 0.0,
        saved: false,
        paused: false,
        file_type: "image".into(),
        is_local: false,
        viewable: false,
    }
}

// What the watcher thread does on every tick (main.rs start_file_watcher).
fn set_files(app: &MainWindow, names: &[&str]) {
    let rows: Vec<keibidrop_rust::FileInfo> = names.iter().map(|n| remote_file(n)).collect();
    keibidrop_rust::sync_file_list(app, rows);
}

fn connected_no_fuse(app: &MainWindow) {
    app.set_fuse_mode(false);
    app.set_current_screen(1);
    set_files(app, &["signal.jpeg"]);
}

// The card's action button (Save, Open, the percent while it downloads): 110px,
// or 80px beside X. X is a SmallOutlineButton.
fn save_button(app: &MainWindow) -> ElementHandle {
    let card = ElementHandle::find_by_element_type_name(app, "FileCard")
        .next()
        .expect("no FileCard on the connected screen");
    card.query_descendants()
        .match_type_name("OutlineButton")
        .find_all()
        .into_iter()
        .find(|b| b.size().width > 70.0)
        .expect("no Save button in the card")
}

fn button_text(el: &ElementHandle) -> String {
    el.query_descendants()
        .match_inherits("Text")
        .find_first()
        .and_then(|t| t.accessible_label())
        .map(|s| s.to_string())
        .unwrap_or_default()
}

fn centre(el: &ElementHandle) -> slint::LogicalPosition {
    let p = el.absolute_position();
    let s = el.size();
    slint::LogicalPosition::new(p.x + s.width / 2.0, p.y + s.height / 2.0)
}

fn press(app: &MainWindow, at: slint::LogicalPosition) {
    app.window()
        .dispatch_event(WindowEvent::PointerMoved { position: at });
    app.window().dispatch_event(WindowEvent::PointerPressed {
        position: at,
        button: PointerEventButton::Left,
    });
}

fn release(app: &MainWindow, at: slint::LogicalPosition) {
    app.window().dispatch_event(WindowEvent::PointerReleased {
        position: at,
        button: PointerEventButton::Left,
    });
}

fn record_saves(app: &MainWindow) -> Rc<RefCell<Vec<String>>> {
    let saves = Rc::new(RefCell::new(Vec::<String>::new()));
    let seen = saves.clone();
    app.on_save_file(move |name| seen.borrow_mut().push(name.to_string()));
    saves
}

#[test]
fn first_save_click_fires_once_and_leaves_the_card_to_the_handler() {
    let app = app();
    connected_no_fuse(&app);
    let saves = record_saves(&app);

    let btn = save_button(&app);
    assert_eq!(button_text(&btn), "Save");
    let at = centre(&btn);
    press(&app, at);
    release(&app, at);

    assert_eq!(
        saves.borrow().as_slice(),
        ["signal.jpeg"],
        "one click, one save"
    );
    // The .slint layer changes nothing by itself; the cue is the handler's job
    // (main.rs on_save_file calls mark_row_downloading), pinned below.
    assert_eq!(
        button_text(&save_button(&app)),
        "Save",
        "the card waits for the handler"
    );
}

#[test]
fn marking_a_row_downloading_shows_the_cue_at_once() {
    let app = app();
    connected_no_fuse(&app);
    assert_eq!(button_text(&save_button(&app)), "Save");

    assert!(keibidrop_rust::mark_row_downloading(
        &app.get_file_list(),
        "signal.jpeg"
    ));
    assert_eq!(
        button_text(&save_button(&app)),
        "0%",
        "progress shows on the click itself"
    );
    let card = ElementHandle::find_by_element_type_name(&app, "FileCard")
        .next()
        .unwrap();
    assert!(
        card.query_descendants()
            .match_type_name("ProgressRing")
            .find_first()
            .is_some(),
        "progress ring on the card"
    );

    assert!(
        !keibidrop_rust::mark_row_downloading(&app.get_file_list(), "missing.bin"),
        "unknown name touches nothing"
    );
}

#[test]
fn save_click_across_a_list_rebuild() {
    let app = app();
    connected_no_fuse(&app);
    let saves = record_saves(&app);

    let at = centre(&save_button(&app));
    press(&app, at);
    // The watcher tick lands between press and release.
    set_files(&app, &["signal.jpeg"]);
    release(&app, at);

    eprintln!(
        "RECORD save_file calls with a rebuild mid-click: {:?}",
        saves.borrow()
    );
    assert_eq!(
        saves.borrow().as_slice(),
        ["signal.jpeg"],
        "a click that spans a list rebuild"
    );
}

#[test]
fn save_click_after_a_list_rebuild() {
    let app = app();
    connected_no_fuse(&app);
    let saves = record_saves(&app);

    // A tick before the click: the card is a new instance, the click is whole.
    set_files(&app, &["signal.jpeg"]);
    let at = centre(&save_button(&app));
    press(&app, at);
    release(&app, at);
    assert_eq!(saves.borrow().as_slice(), ["signal.jpeg"]);
}

// The logo and the "..." pill sit at one place and size on every screen, and
// a wider window centres the Figma column around them rather than leaving
// them at the left.
#[test]
fn logo_and_menu_pill_keep_their_place_on_every_screen_and_size() {
    let app = app();
    let header = |app: &MainWindow| {
        let (menu, logo) = (one(app, "Menu"), one(app, "KEIBIDROP"));
        (
            menu.absolute_position(),
            menu.size(),
            logo.absolute_position(),
            logo.size(),
        )
    };
    for (w, h) in [(WIN_W, WIN_H), (1600, 1000)] {
        app.window().set_size(slint::PhysicalSize::new(w, h));
        let at: Vec<_> = (0..4)
            .map(|screen| {
                app.set_current_screen(screen);
                header(&app)
            })
            .collect();
        assert!(
            at.iter().all(|p| *p == at[0]),
            "{}x{}: the header moves between screens: {:?}",
            w,
            h,
            at
        );
        if w != WIN_W {
            app.window()
                .set_size(slint::PhysicalSize::new(WIN_W, WIN_H));
            app.set_current_screen(0);
            let base = header(&app);
            let shift = (w - WIN_W) as f32 / 2.0;
            // Her pill is 201.04px wide, which f32 does not hold exactly.
            let centred = |moved: f32| (moved - shift).abs() < 0.01;
            assert!(
                centred(at[0].0.x - base.0.x),
                "the pill's column is not centred: {} for {}",
                at[0].0.x - base.0.x,
                shift
            );
            assert!(
                centred(at[0].2.x - base.2.x),
                "the logo's column is not centred: {} for {}",
                at[0].2.x - base.2.x,
                shift
            );
            assert_eq!(
                (at[0].0.y, at[0].2.y),
                (base.0.y, base.2.y),
                "the header moved down"
            );
        }
    }
}

// Her Teleport card (Figma Screen 14): its X ends the session.
#[test]
fn the_teleport_card_x_disconnects() {
    let app = app();
    app.set_current_screen(2);
    let fired = Rc::new(Cell::new(false));
    let f = fired.clone();
    app.on_disconnect_pressed(move || f.set(true));
    one(&app, "Disconnect").invoke_accessible_default_action();
    assert!(fired.get(), "the card's X did not disconnect");
}

#[test]
fn how_it_works_opens_help_on_the_teleport_screen() {
    let app = app();
    app.set_current_screen(2);
    one(&app, "How it works?").invoke_accessible_default_action();
    assert!(app.get_help_visible(), "help did not open");
}

// The Teleport switch keeps its job; while it is off it names her mode.
#[test]
fn the_teleport_switch_says_direct_transfer_while_off() {
    let app = app();
    app.set_fuse_available(true);
    app.set_fuse_mode(false);
    let count = |label: &str| ElementHandle::find_by_accessible_label(&app, label).count();
    assert_eq!(
        (count("Direct transfer"), count("Select files to send")),
        (1, 1)
    );
    toggle(&app, "Teleport").invoke_accessible_default_action();
    assert!(app.get_fuse_mode(), "the switch did not turn Teleport on");
    assert_eq!(
        count("Direct transfer"),
        0,
        "Direct transfer still shown with Teleport on"
    );
    assert_eq!(count("Instantly open shared files"), 1);
}

#[test]
fn add_ring_opens_the_picker() {
    let app = app();
    connected_no_fuse(&app);
    let picked = Rc::new(Cell::new(0));
    let p = picked.clone();
    app.on_add_file_pressed(move || p.set(p.get() + 1));
    one(&app, "Add files").invoke_accessible_default_action();
    assert_eq!(picked.get(), 1);
}

// While a file downloads its action shows the percent; a click pauses it.
#[test]
fn a_download_pauses_from_its_card() {
    let app = app();
    connected_no_fuse(&app);
    let paused = Rc::new(RefCell::new(Vec::<String>::new()));
    let seen = paused.clone();
    app.on_pause_file(move |name| seen.borrow_mut().push(name.to_string()));
    assert!(keibidrop_rust::mark_row_downloading(
        &app.get_file_list(),
        "signal.jpeg"
    ));

    let at = centre(&save_button(&app));
    press(&app, at);
    release(&app, at);
    assert_eq!(paused.borrow().as_slice(), ["signal.jpeg"]);
}

// The grid makes cards for the rows in view only (a folder of 12,789 files
// froze it) and hands them to other files as it scrolls: each file must still
// land in its own row and column.
#[test]
fn a_scrolled_grid_shows_each_file_in_its_place() {
    let app = app();
    connected_no_fuse(&app);
    let names: Vec<String> = (0..1000).map(|i| format!("f{i:04}.txt")).collect();
    set_files(&app, &names.iter().map(String::as_str).collect::<Vec<_>>());
    let at = |name: &str| {
        ElementHandle::find_by_accessible_label(&app, name)
            .next()
            .map(|e| e.absolute_position())
    };

    let (top_left, top_fifth) = (
        at("f0000.txt").expect("first file"),
        at("f0004.txt").expect("fifth file"),
    );
    assert!(at("f0040.txt").is_none(), "row 10 is out of view");

    // Ten rows down: the 41st file takes the first file's place.
    app.window().dispatch_event(WindowEvent::PointerScrolled {
        position: slint::LogicalPosition::new(500.0, 500.0),
        delta_x: 0.0,
        delta_y: -1830.0,
    });
    assert!(at("f0000.txt").is_none(), "row 0 still in view");
    assert_eq!(
        at("f0040.txt"),
        Some(top_left),
        "41st file not at the top left"
    );
    assert_eq!(at("f0044.txt"), Some(top_fifth), "45th file not under it");
}

#[test]
fn save_all_is_in_the_menu_on_the_no_fuse_screen() {
    let app = app();
    connected_no_fuse(&app);
    let fired = Rc::new(Cell::new(false));
    let f = fired.clone();
    app.on_save_all_pressed(move || f.set(true));
    one(&app, "Menu").invoke_accessible_default_action();
    // Her order: Disconnect first.
    let row = |label: &str| one(&app, label).absolute_position().y;
    assert!(
        row("Disconnect") < row("Save all"),
        "Disconnect is not the first row"
    );
    one(&app, "Save all").invoke_accessible_default_action();
    assert!(fired.get(), "Save all did not fire save_all_pressed");
    assert!(!app.get_menu_open(), "the menu stayed open");
}

// A connected screen's help has no line about fingerprints, and its card
// closes up under the steps: no gap where the connect screen explains contacts.
#[test]
fn connected_help_drops_the_fingerprint_line_and_the_gap() {
    let app = app();
    app.set_help_visible(true);
    let line = "Exchange fingerprints to establish a secure connection";
    let count = |app: &MainWindow| ElementHandle::find_by_accessible_label(app, line).count();
    assert_eq!(count(&app), 1, "the connect screen's help lost its line");
    let on_connect = one(&app, "Question?").absolute_position().y;
    app.set_current_screen(2);
    assert_eq!(
        count(&app),
        0,
        "a connected screen's help still talks about fingerprints"
    );
    let on_teleport = one(&app, "Question?").absolute_position().y;
    assert_eq!(on_connect - on_teleport, 74.0, "the card did not close up");
}

// The first-connect offer: Save keeps the friend, No thanks tells
// Rust not to offer them again; both close it.
#[test]
fn save_contact_offer_saves_or_declines() {
    let app = app();
    app.set_current_screen(2);
    let declined = Rc::new(Cell::new(0));
    let d = declined.clone();
    app.on_save_contact_declined(move || d.set(d.get() + 1));
    app.set_save_contact_visible(true);
    one(&app, "No thanks").invoke_accessible_default_action();
    assert_eq!(declined.get(), 1, "No thanks did not reach Rust");
    assert!(
        !app.get_save_contact_visible(),
        "No thanks left the offer open"
    );

    let saved = Rc::new(RefCell::new(Vec::<String>::new()));
    let s = saved.clone();
    app.on_save_peer_as_contact(move |n| s.borrow_mut().push(n.to_string()));
    app.set_save_contact_visible(true);
    app.set_save_contact_name("Ana".into());
    one(&app, "Save").invoke_accessible_default_action();
    assert_eq!(saved.borrow().as_slice(), ["Ana"]);
    assert!(!app.get_save_contact_visible(), "Save left the offer open");
    assert_eq!(declined.get(), 1, "Save counted as a decline");
}

// Her folder and its title open the Teleport Folder, as Open Folder does.
#[test]
fn the_teleport_folder_and_title_open_the_folder() {
    let app = app();
    app.set_current_screen(2);
    let opened = Rc::new(Cell::new(0));
    let o = opened.clone();
    app.on_open_folder_pressed(move || o.set(o.get() + 1));
    one(&app, "Open Teleport Folder").invoke_accessible_default_action();
    one(&app, "Open Folder").invoke_accessible_default_action();
    assert_eq!(opened.get(), 2);
}

// ---- Send with KeibiDrop and the update chip ------------------------------

fn contacts_model(names: &[&str]) -> slint::ModelRc<keibidrop_rust::ContactInfo> {
    let rows: Vec<keibidrop_rust::ContactInfo> = names
        .iter()
        .map(|n| keibidrop_rust::ContactInfo {
            name: (*n).into(),
            fingerprint: "AbCdEfGhIjKlMnOp...".into(),
            online: true,
            auto_connect: false,
        })
        .collect();
    slint::ModelRc::new(slint::VecModel::from(rows))
}

fn names_model(names: &[&str]) -> slint::ModelRc<slint::SharedString> {
    let rows: Vec<slint::SharedString> = names.iter().map(|n| (*n).into()).collect();
    slint::ModelRc::new(slint::VecModel::from(rows))
}

// The queued names are on the card, Send waits for a friend, the picked
// friend's name reaches the callback, Cancel closes without a send.
#[test]
fn the_send_dialog_lists_the_queued_names_and_needs_a_friend() {
    let app = app();
    app.set_contacts(contacts_model(&["Bob", "Alice"]));
    app.set_send_names(names_model(&["trip.jpg", "notes.txt", "photo.heic"]));
    app.set_send_visible(true);
    let sent = Rc::new(RefCell::new(String::new()));
    let cancelled = Rc::new(Cell::new(0));
    {
        let sent = sent.clone();
        app.on_send_confirm(move |name| *sent.borrow_mut() = name.to_string());
        let cancelled = cancelled.clone();
        app.on_send_cancel(move || cancelled.set(cancelled.get() + 1));
    }
    for name in ["trip.jpg", "notes.txt", "photo.heic"] {
        assert_on_screen(&one(&app, name), name);
    }
    one(&app, "Send files").invoke_accessible_default_action();
    assert!(sent.borrow().is_empty(), "Send sent with no friend picked");
    one(&app, "Send to Alice").invoke_accessible_default_action();
    assert_eq!(app.get_send_selected(), 1);
    one(&app, "Send files").invoke_accessible_default_action();
    assert_eq!(sent.borrow().as_str(), "Alice");

    app.set_send_visible(true);
    one(&app, "Cancel send").invoke_accessible_default_action();
    assert_eq!(cancelled.get(), 1);
    assert_eq!(sent.borrow().as_str(), "Alice", "cancel did not send again");
}

// A person can see and click what the dialog asks for: the friends, Send and
// Cancel lie inside the window. The test above presses them through
// accessibility actions, which work off screen too.
#[test]
fn the_send_dialog_buttons_and_friends_are_on_screen() {
    let app = app();
    app.set_contacts(contacts_model(&["Bob", "Alice"]));
    app.set_send_names(names_model(&["trip.jpg"]));
    app.set_send_visible(true);
    for label in ["Send to Bob", "Send to Alice", "Send files", "Cancel send"] {
        let el = one(&app, label);
        assert_on_screen(&el, label);
        let (x, w) = (el.absolute_position().x, el.size().width);
        assert!(
            x >= 0.0 && x + w <= WIN_W as f32,
            "{label} leaves the window sideways: x={x} w={w}"
        );
    }
    // The card sits under the Overlay's heading, not over it.
    let sub = one(&app, "1 file queued");
    let first = one(&app, "trip.jpg");
    assert!(
        first.absolute_position().y >= sub.absolute_position().y + sub.size().height,
        "the card covers the heading: first name at y={}, subheading ends at y={}",
        first.absolute_position().y,
        sub.absolute_position().y + sub.size().height
    );
}

// The smallest window the app allows, zoomed the way main.rs fit_zoom does:
// 858x547 pixels at Theme.zoom-min (0.75). The card stays whole inside it.
#[test]
fn the_send_dialog_buttons_stay_on_screen_in_the_smallest_window() {
    let app = app();
    let (w, h, zoom) = (858u32, 547u32, 0.75f32);
    app.window().set_size(slint::PhysicalSize::new(w, h));
    app.set_zoom(zoom);
    app.window()
        .dispatch_event(slint::platform::WindowEvent::ScaleFactorChanged { scale_factor: zoom });
    let (lw, lh) = (w as f32 / zoom, h as f32 / zoom); // the logical window
    app.set_contacts(contacts_model(&["Bob"]));
    app.set_send_names(names_model(&["trip.jpg"]));
    app.set_send_visible(true);
    for label in ["Send to Bob", "Send files", "Cancel send"] {
        let el = one(&app, label);
        let (p, s) = (el.absolute_position(), el.size());
        assert!(s.width > 0.0 && s.height > 0.0, "{label} has no size");
        assert!(
            p.x >= 0.0 && p.y >= 0.0 && p.x + s.width <= lw + 0.5 && p.y + s.height <= lh + 0.5,
            "{label} leaves the {w}x{h} window at zoom {zoom}: x={} y={} w={} h={}",
            p.x,
            p.y,
            s.width,
            s.height
        );
    }
}

// The chip names the version, its click fires the opener, "Check now" in
// Settings asks again.
#[test]
fn the_update_chip_names_the_version_and_check_now_asks_again() {
    let app = app();
    let opened = Rc::new(Cell::new(0));
    let asked = Rc::new(Cell::new(0));
    {
        let opened = opened.clone();
        app.on_open_update_page(move || opened.set(opened.get() + 1));
        let asked = asked.clone();
        app.on_check_update_now(move || asked.set(asked.get() + 1));
    }
    assert!(
        ElementHandle::find_by_accessible_label(&app, "Update notice")
            .next()
            .is_none(),
        "no chip before a newer version is known"
    );
    app.set_update_available("0.7.0".into());
    app.set_update_hint("brew upgrade keibidrop".into());
    let chip = one(&app, "Update notice");
    assert_on_screen(&chip, "update chip");
    chip.invoke_accessible_default_action();
    assert_eq!(opened.get(), 1);

    // "Check for updates" and its "Check now" sit in the Advanced section.
    app.set_settings_visible(true);
    open_advanced(&app);
    one(&app, "Check now").invoke_accessible_default_action();
    assert_eq!(asked.get(), 1);
}

// Paths that arrive within a second (Explorer's one process per item, the
// Finder service's batch) make ONE dialog; a quiet second closes the batch.
#[test]
fn paths_within_a_second_join_one_send_dialog() {
    use keibidrop_rust::sendqueue::{display_name, SendCollector, JOIN_WINDOW};
    use slint::Model;
    use std::time::{Duration, Instant};
    let t0 = Instant::now();
    let mut batch = SendCollector::default();
    batch.push("/Users/bob/Pictures/trip.jpg", t0);
    batch.push("/Users/bob/notes.txt", t0 + Duration::from_millis(250));
    batch.push(
        "/Users/bob/Pictures/trip.jpg",
        t0 + Duration::from_millis(400),
    );
    batch.push("/Users/bob/photo.heic", t0 + Duration::from_millis(800));
    assert!(
        !batch.due(t0 + Duration::from_millis(1500)),
        "the last path restarted the window"
    );
    assert!(batch.due(t0 + Duration::from_millis(800) + JOIN_WINDOW));
    let names: Vec<String> = batch.take().iter().map(|p| display_name(p)).collect();
    assert_eq!(names, vec!["trip.jpg", "notes.txt", "photo.heic"]);
    assert!(batch.is_empty(), "the next batch starts empty");

    let app = app();
    app.set_send_names(names_model(&["trip.jpg", "notes.txt", "photo.heic"]));
    app.set_send_visible(true);
    assert_eq!(app.get_send_names().row_count(), 3);
}

// Windows only: the WinFsp notice sits on the Settings card with its link.
#[test]
fn the_winfsp_notice_shows_on_windows_only() {
    let app = app();
    app.set_settings_visible(true);
    assert!(
        ElementHandle::find_by_accessible_label(&app, "WinFsp notice")
            .next()
            .is_none()
    );
    let opened = Rc::new(Cell::new(0));
    {
        let opened = opened.clone();
        app.on_open_winfsp_page(move || opened.set(opened.get() + 1));
    }
    app.set_windows(true);
    scroll_settings_to_end(&app);
    one(&app, "WinFsp notice").invoke_accessible_default_action();
    assert_eq!(opened.get(), 1);
}

// In Local mode the friend field takes an address: its lines say address, not
// code.
#[test]
fn local_mode_lines_say_address_not_code() {
    let app = app();
    app.set_local_mode(true);
    app.set_peer_code_added(true);
    one(&app, "Friend's address added");
    assert_eq!(
        ElementHandle::find_by_accessible_label(&app, "Friend's code added").count(),
        0,
        "Local mode still says code"
    );
    app.set_peer_code_added(false);
    app.set_peer_code_error(true);
    one(
        &app,
        "Invalid address. Check the address shown on your friend's screen.",
    );
}

// A click on the toast asks Rust to copy its text, so a long error can be
// pasted into a report.
#[test]
fn a_click_on_the_toast_asks_to_copy_it() {
    let app = app();
    let clicked = Rc::new(Cell::new(0));
    let c = clicked.clone();
    app.on_toast_clicked(move || c.set(c.get() + 1));
    app.set_toast_message("Could not save the setting.".into());
    one(&app, "Copy this message").invoke_accessible_default_action();
    assert_eq!(clicked.get(), 1, "the toast did not ask to copy its text");
}

// With a tray icon the header X hides the window and KeibiDrop goes on: a
// screen reader hears "Close window", not "Quit".
#[test]
fn the_header_x_says_close_window_when_a_tray_exists() {
    let app = app();
    assert_eq!(
        ElementHandle::find_by_accessible_label(&app, "Close window").count(),
        0,
        "no tray yet: the X quits"
    );
    app.set_tray_present(true);
    one(&app, "Close window");
}

// ---- The request card: a request or a file offer that waits for an answer ----

use keibidrop_rust::answer::{Answer, Queue, Waiting};

fn waiting(what: Answer, title: &str) -> Waiting {
    Waiting {
        what,
        title: title.into(),
        body: "Their words: apple river stone cloud. Your words: maple tiger lamp ocean.".into(),
    }
}

// Every Accept and Decline the card sent, in order.
fn record_answers(app: &MainWindow) -> Rc<RefCell<Vec<(String, String, bool)>>> {
    let got = Rc::new(RefCell::new(Vec::new()));
    let g = got.clone();
    app.on_answer_request(move |kind, key, accept| {
        g.borrow_mut()
            .push((kind.to_string(), key.to_string(), accept))
    });
    got
}

fn card_shown(app: &MainWindow) -> bool {
    ElementHandle::find_by_accessible_label(app, "Accept")
        .next()
        .is_some()
}

#[test]
fn request_card_shows_a_connect_request_and_a_file_offer() {
    let app = app();
    assert!(!card_shown(&app), "a card with nothing waiting");
    for w in [
        waiting(Answer::Request("fp1".into()), "Laptop wants to connect"),
        waiting(
            Answer::Offer("o1".into()),
            "Alice is sending 3 files (2.1 GB)",
        ),
    ] {
        keibidrop_rust::show_request(&app, Some(&w));
        assert_on_screen(&one(&app, &w.title), "the card's title");
        assert_on_screen(&one(&app, &w.body), "the card's words");
        assert_on_screen(&one(&app, "Accept"), "Accept");
        assert_on_screen(&one(&app, "Decline"), "Decline");
        assert!(app.get_overlay_open(), "the card blurs the window");
    }
}

#[test]
fn request_card_buttons_send_the_typed_answer_once() {
    let app = app();
    let got = record_answers(&app);
    keibidrop_rust::show_request(
        &app,
        Some(&waiting(
            Answer::Request("fp1".into()),
            "Laptop wants to connect",
        )),
    );
    one(&app, "Accept").invoke_accessible_default_action();
    one(&app, "Accept").invoke_accessible_default_action();
    one(&app, "Decline").invoke_accessible_default_action();
    assert_eq!(
        *got.borrow(),
        vec![("request".to_string(), "fp1".to_string(), true)]
    );

    keibidrop_rust::show_request(
        &app,
        Some(&waiting(
            Answer::Offer("o1".into()),
            "Alice is sending 1 file",
        )),
    );
    one(&app, "Decline").invoke_accessible_default_action();
    one(&app, "Decline").invoke_accessible_default_action();
    assert_eq!(
        got.borrow().last(),
        Some(&("offer".to_string(), "o1".to_string(), false))
    );
    assert_eq!(got.borrow().len(), 2, "one answer per card");
}

#[test]
fn request_card_refused_accept_says_why_and_stays() {
    let app = app();
    let got = record_answers(&app);
    keibidrop_rust::show_request(
        &app,
        Some(&waiting(
            Answer::Request("fp1".into()),
            "Laptop wants to connect",
        )),
    );
    one(&app, "Accept").invoke_accessible_default_action();
    // What main.rs answer does when the engine refuses the accept.
    let why = "You are connected to another friend. Disconnect first.";
    app.set_request_note(why.into());
    app.set_request_busy(false);
    assert_on_screen(&one(&app, why), "the refusal");
    assert!(card_shown(&app), "the card went after a refused accept");
    one(&app, "Accept").invoke_accessible_default_action();
    assert_eq!(got.borrow().len(), 2, "Accept again after the refusal");
}

#[test]
fn request_card_goes_when_the_request_goes_and_the_next_follows() {
    let app = app();
    let mut q = Queue::default();
    let first = waiting(Answer::Request("fp1".into()), "Laptop wants to connect");
    let second = waiting(Answer::Offer("o1".into()), "Alice is sending 1 file");

    let shown = q.update(vec![first.clone(), second.clone()]);
    keibidrop_rust::show_request(&app, shown.as_ref());
    assert_eq!(app.get_request_key(), "fp1", "the oldest shows first");

    // The first is answered elsewhere (a notification, the tray).
    let shown = q.update(vec![second.clone()]);
    keibidrop_rust::show_request(&app, shown.as_ref());
    assert_eq!(app.get_request_key(), "o1", "the next follows");
    assert_on_screen(&one(&app, &second.title), "the next card's title");

    let shown = q.update(vec![]);
    keibidrop_rust::show_request(&app, shown.as_ref());
    assert!(!card_shown(&app), "the card stayed after its request went");
    assert!(!app.get_overlay_open());
}

#[test]
fn header_x_sets_the_request_card_aside() {
    let app = app();
    let aside = Rc::new(RefCell::new(Vec::new()));
    let a = aside.clone();
    app.on_request_set_aside(move |kind, key| {
        a.borrow_mut().push((kind.to_string(), key.to_string()))
    });
    let mut q = Queue::default();
    let first = waiting(Answer::Request("fp1".into()), "Laptop wants to connect");
    let second = waiting(Answer::Offer("o1".into()), "Alice is sending 1 file");
    keibidrop_rust::show_request(&app, q.update(vec![first.clone()]).as_ref());

    one(&app, "Close").invoke_accessible_default_action();
    assert_eq!(
        *aside.borrow(),
        vec![("request".to_string(), "fp1".to_string())]
    );
    // What main.rs does with it: the card hides until the request goes, and a
    // later one shows meanwhile.
    q.set_aside(Answer::Request("fp1".into()));
    assert_eq!(q.update(vec![first.clone()]), None);
    assert_eq!(
        q.update(vec![first.clone(), second.clone()]),
        Some(second.clone())
    );
    assert_eq!(q.update(vec![second.clone()]), Some(second.clone()));
    assert_eq!(
        q.update(vec![second.clone(), first.clone()]),
        Some(second.clone()),
        "a request that came back after it went is new"
    );
}

#[test]
fn a_notification_carries_what_it_answers() {
    for what in [Answer::Request("fp1".into()), Answer::Offer("o1".into())] {
        let (kind, key) = what.parts();
        assert_eq!(Answer::from_parts(kind, key), Some(what.clone()));
    }
    // A notification from an older build carries a code only: no answer.
    assert_eq!(Answer::from_parts("", "fp1"), None);
    assert_eq!(Answer::from_parts("offer", ""), None);
}

// ---- One code connects both: the new view's first screen ----

fn tap(app: &MainWindow, label: &str) {
    one(app, label).invoke_accessible_default_action();
}

fn absent(app: &MainWindow, label: &str) -> bool {
    ElementHandle::find_by_accessible_label(app, label)
        .next()
        .is_none()
}

// Records the presses of the two cards by name.
fn record_presses(app: &MainWindow) -> Rc<RefCell<Vec<String>>> {
    let seen = Rc::new(RefCell::new(Vec::new()));
    let s = seen.clone();
    app.on_add_make(move |form, own| s.borrow_mut().push(format!("make {form} own={own}")));
    let s = seen.clone();
    app.on_add_copy(move || s.borrow_mut().push("copy".into()));
    let s = seen.clone();
    app.on_add_cancel(move || s.borrow_mut().push("cancel invite".into()));
    let s = seen.clone();
    app.on_add_peer_code(move || s.borrow_mut().push("look up".into()));
    let s = seen.clone();
    app.on_connect_pressed(move || s.borrow_mut().push("connect".into()));
    let s = seen.clone();
    app.on_cancel_connect_pressed(move || s.borrow_mut().push("cancel connect".into()));
    seen
}

fn open_invite(app: &MainWindow, form: &str, text: &str) {
    app.set_add_id("id".into());
    app.set_add_form(form.into());
    app.set_add_text(text.into());
    app.set_add_expires("22:31".into());
}

// People looked for the short code and did not find it (2026-12-29): it was behind a
// button called Invite link. It is on the first screen, one press away.
#[test]
fn the_first_screen_makes_a_code_or_a_link_with_one_press() {
    let app = app();
    assert!(app.get_new_view(), "the app must start in the new view");
    let seen = record_presses(&app);
    tap(&app, "Show code");
    tap(&app, "Copy link");
    toggle(&app, "Own device").invoke_accessible_default_action();
    tap(&app, "Show code");
    app.set_add_busy(true);
    tap(&app, "Show code"); // the relay is being asked
    assert_eq!(
        *seen.borrow(),
        vec![
            "make code own=false",
            "make link own=false",
            "make code own=true"
        ]
    );
}

// Each press used to make another invite, eleven in one evening, and none could
// be seen. The open one is shown, to send again or to cancel.
#[test]
fn an_open_invite_is_shown_and_not_made_again() {
    let app = app();
    let seen = record_presses(&app);
    open_invite(&app, "code", "K7Q2-M4XP");
    assert!(
        absent(&app, "Show code"),
        "a second invite is one press away"
    );
    let shown = one(&app, "Your invite code");
    assert_on_screen(&shown, "the code");
    assert_eq!(shown.accessible_value().unwrap(), "K7Q2-M4XP");
    tap(&app, "Copy code");
    tap(&app, "Cancel invite");
    open_invite(&app, "link", "https://keibidrop.com/join.html#i=abc");
    assert!(absent(&app, "Copy code"));
    tap(&app, "Copy link");
    assert_eq!(*seen.borrow(), vec!["copy", "cancel invite", "copy"]);
}

// One press reads the code and connects. Join only read it, and the same button
// then said Connect: both people waited for the other (2026-12-30). A link that
// the system opened is read already and waits for a press on Connect.
#[test]
fn join_connects_with_one_press_and_the_same_button_cancels() {
    let app = app();
    let seen = record_presses(&app);
    tap(&app, "Join"); // nothing typed
    app.set_peer_code("K7Q2M4XP".into());
    tap(&app, "Join");
    app.set_peer_code_added(true);
    tap(&app, "Connect");
    app.set_room_action(1);
    tap(&app, "Cancel");
    app.set_room_action(3); // disconnecting
    tap(&app, "Cancel");
    assert_eq!(*seen.borrow(), vec!["connect", "connect", "cancel connect"]);
}

#[test]
fn enter_in_the_join_field_connects_too() {
    let app = app();
    let seen = record_presses(&app);
    app.set_peer_code("K7Q2M4XP".into());
    let join = one(&app, "Join");
    let at = slint::LogicalPosition::new(
        join.absolute_position().x - 60.0,
        join.absolute_position().y + join.size().height / 2.0,
    );
    press(&app, at);
    release(&app, at);
    press_enter(&app);
    assert_eq!(*seen.borrow(), vec!["connect"]);
}

// The friend is told to accept only when this screen shows their safety words.
// They went away with the press on Connect, before the friend could ask.
#[test]
fn the_words_of_the_friend_stay_while_this_side_waits() {
    let app = app();
    app.set_peer_code_added(true);
    app.set_join_fp("fp".into());
    app.set_peer_code_hint("Found Kai. Safety words: pin food rack game.".into());
    app.set_room_action(1);
    app.set_connect_status("Waiting for Kai".into());
    let line =
        "Waiting for your friend to press Accept.\nFound Kai. Safety words: pin food rack game.";
    assert_on_screen(&one(&app, line), "the words");
    app.set_join_fp("".into()); // a long code: the engine's own words
    assert_eq!(count(&app, "Waiting for Kai"), 1);
    app.set_room_action(3);
    assert_eq!(count(&app, "Disconnecting..."), 1);
}

// ---- Whose connect the screen shows -------------------------------------

use keibidrop_rust::dial::{Dial, Show};

// The engine's state as the window reads it, once a second.
fn look(dial: &mut Dial, states: &[&str]) -> Vec<Show> {
    states.iter().map(|s| dial.look(s, false)).collect()
}

const IDLE: &str = "idle";
const WAITING: &str = "waiting_for_peer";
const UP: &str = "connected";

#[test]
fn the_engines_own_connect_shows_lands_once_and_ends() {
    let mut dial = Dial::default();
    assert_eq!(
        look(&mut dial, &[IDLE, WAITING, WAITING, UP, UP, IDLE]),
        [
            Show::Same,
            Show::Connecting,
            Show::Connecting,
            Show::Session,
            Show::Same,
            Show::Same
        ]
    );
    // It gave up; a connect faster than one look; a redial with no idle between.
    assert_eq!(
        look(&mut dial, &[WAITING, IDLE, UP, WAITING, UP]),
        [
            Show::Connecting,
            Show::Ended,
            Show::Session,
            Show::Connecting,
            Show::Session
        ]
    );
}

// A press that runs the connect itself also lands and ends it itself.
#[test]
fn a_press_that_connects_itself_is_left_alone() {
    let mut dial = Dial::default();
    for state in [WAITING, UP, IDLE, WAITING, UP] {
        assert_eq!(dial.look(state, true), Show::Same, "{state}");
    }
    assert!(!dial.ends_with_words(IDLE, true));
}

// Until the answer is out the engine still says idle. The button said Connect
// again in that second, and a second press answered "no request is waiting".
#[test]
fn an_answer_on_its_way_is_not_an_idle_screen() {
    let mut dial = Dial::Answering;
    assert_eq!(dial.look(IDLE, true), Show::Same);
    assert_eq!(dial, Dial::Answering);
    assert_eq!(dial.look(WAITING, true), Show::Connecting);
    assert_eq!(dial.look(UP, true), Show::Session);

    let mut fast = Dial::Answering;
    assert_eq!(fast.look(UP, true), Show::Session);
}

// The engine needs a moment to stop, and the screen went back to Cancel.
#[test]
fn a_cancelled_connect_does_not_come_back() {
    let mut dial = Dial::Cancelled;
    assert_eq!(
        look(&mut dial, &[WAITING, WAITING, IDLE, WAITING]),
        [Show::Same, Show::Same, Show::Same, Show::Connecting]
    );
    // It was too late: the session is up, and the screen says so.
    let mut late = Dial::Cancelled;
    assert_eq!(look(&mut late, &[WAITING, UP]), [Show::Same, Show::Session]);
}

// The engine's words come as events: while it connects they say how far it is,
// after it they say why there is no session. That reason was shown for less than
// a second, because the screen still took it for progress.
#[test]
fn the_reason_of_a_failed_connect_is_told_from_progress() {
    for mut dial in [Dial::Answering, Dial::Connecting, Dial::Idle] {
        let was = dial;
        let connecting = was != Dial::Idle;
        assert!(!dial.ends_with_words(WAITING, connecting), "{was:?}");
        assert_eq!(dial, was);
        assert!(dial.ends_with_words(IDLE, connecting), "{was:?}");
        assert_eq!(dial, Dial::Idle);
        assert_eq!(dial.look(IDLE, false), Show::Same, "the reason stays");
    }
}

// An invite needs one answer. "You both press Connect" is for the long codes of
// 0.5, in the new view and in the old one.
#[test]
fn only_a_long_code_needs_both_to_press_connect() {
    let app = app();
    app.set_peer_code_added(true);
    app.set_peer_code_hint("Found Kai's laptop.".into());
    app.set_join_fp("fp".into());
    assert_eq!(count(&app, "Found Kai's laptop."), 1);
    app.set_new_view(false);
    assert!(absent(&app, "You both press Connect."));

    app.set_join_fp("".into());
    assert_eq!(count(&app, "You both press Connect."), 1);
    app.set_new_view(true);
    assert_eq!(
        count(&app, "Found Kai's laptop. You both press Connect."),
        1
    );
}

fn count(app: &MainWindow, label: &str) -> usize {
    ElementHandle::find_by_accessible_label(app, label).count()
}

// The connect screen is absolutely positioned: the cards end above the contacts
// panel (y=546) and nothing in them overlaps.
#[test]
fn the_new_cards_fit_above_the_contacts() {
    let app = app();
    for open in [false, true] {
        let first = if open {
            open_invite(&app, "code", "K7Q2-M4XP");
            ["Your invite code", "Copy code", "Cancel invite"]
        } else {
            ["Show code", "Copy link", "Own device"]
        };
        let mut boxes = Vec::new();
        for label in first.iter().chain(&["Join", "Copy my long code"]) {
            let el = ElementHandle::find_by_accessible_label(&app, label)
                .next()
                .unwrap_or_else(|| panic!("no {label}"));
            let (at, size) = (el.absolute_position(), el.size());
            assert!(at.y + size.height <= 546.0, "{label} covers the contacts");
            for (other, x, y, w, h) in &boxes {
                assert!(
                    at.x >= x + w
                        || at.x + size.width <= *x
                        || at.y >= y + h
                        || at.y + size.height <= *y,
                    "{label} covers {other}"
                );
            }
            boxes.push((*label, at.x, at.y, size.width, size.height));
        }
    }
}

// Neither the local network nor incognito can use an invite: both keep the two
// long codes.
#[test]
fn local_mode_and_incognito_keep_the_long_codes() {
    let app = app();
    assert!(absent(&app, "Copy my code"));
    app.set_incognito_mode(true);
    assert!(absent(&app, "Show code") && !absent(&app, "Copy my code"));
    app.set_incognito_mode(false);
    app.set_local_mode(true);
    assert!(absent(&app, "Show code") && !absent(&app, "Copy my code"));
}

// The chip that switches the views is for the people who compare them. It says
// what a press does: "Old view" read as what was on the screen.
#[test]
fn the_view_chip_is_off_in_a_release_and_says_what_it_does() {
    const VIEW_CHIP: &str = "Switch between the old view and the new view";
    let app = app();
    assert!(absent(&app, VIEW_CHIP));
    app.set_view_switch(true);
    assert_eq!(count(&app, "Show the old view"), 1);
    tap(&app, VIEW_CHIP);
    assert!(!app.get_new_view());
    assert!(absent(&app, "Show code") && !absent(&app, "Copy invite link"));
    assert_eq!(count(&app, "Show the new view"), 1);
    tap(&app, VIEW_CHIP);
    assert!(app.get_new_view(), "the chip did not switch back");
}
