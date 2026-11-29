//! Invite links opened from outside the app (keibidrop://join/ and kd://join/).
//! macOS sends an Apple Event, handled from before the event loop; Windows and
//! Linux hand argv to the running instance. A link only prefills the screen.

use std::io::{BufRead, BufReader, Read, Write};
use std::net::{SocketAddr, TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::time::Duration;

/// The payload of a join link that passes the strict parse: the 86-character
/// code, `i=<22 characters>`, or a typed code such as `K7F3-Q9ZD`. Anything
/// else is `None`; the engine reads the same forms.
pub fn parse_join_link(url: &str) -> Option<String> {
    let url = url.trim();
    if url.len() > 200 {
        return None;
    }
    let (scheme, rest) = url.split_once("://")?;
    if !scheme.eq_ignore_ascii_case("keibidrop") && !scheme.eq_ignore_ascii_case("kd") {
        return None;
    }
    let rest = rest.strip_prefix("join/")?;
    let payload = rest.strip_suffix('/').unwrap_or(rest);
    let ok = match payload.strip_prefix("i=") {
        Some(secret) => secret.len() == 22 && secret.bytes().all(is_code_byte),
        None => {
            (payload.len() == 86 && payload.bytes().all(is_code_byte)) || is_typed_code(payload)
        }
    };
    ok.then(|| payload.to_string())
}

fn is_code_byte(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b == b'-' || b == b'_'
}

// Four alphanumerics, an optional dash, four alphanumerics.
fn is_typed_code(s: &str) -> bool {
    let plain: Vec<u8> = match s.len() {
        8 => s.bytes().collect(),
        9 if s.as_bytes()[4] == b'-' => s.bytes().filter(|b| *b != b'-').collect(),
        _ => return false,
    };
    plain.len() == 8 && plain.iter().all(|b| b.is_ascii_alphanumeric())
}

// ---- one running instance per config folder ------------------------------

// Where the running app says how to reach it: its loopback address and a
// token, in the config folder, readable by this user only.
const ENDPOINT_FILE: &str = "ui-endpoint";

fn endpoint_path(cfg_dir: &Path) -> PathBuf {
    cfg_dir.join(ENDPOINT_FILE)
}

/// Hands `message` ("open <link>" or "show") to the instance that wrote the
/// endpoint file, and reports whether one answered. A stale file answers
/// nothing, and the caller starts as usual.
pub fn hand_to_running(cfg_dir: &Path, message: &str) -> bool {
    let Ok(text) = std::fs::read_to_string(endpoint_path(cfg_dir)) else {
        return false;
    };
    let mut lines = text.lines();
    let (Some(addr), Some(token)) = (lines.next(), lines.next()) else {
        return false;
    };
    let Ok(addr) = addr.parse::<SocketAddr>() else {
        return false;
    };
    let Ok(mut stream) = TcpStream::connect_timeout(&addr, Duration::from_millis(500)) else {
        return false;
    };
    let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
    let _ = stream.set_write_timeout(Some(Duration::from_secs(2)));
    if stream
        .write_all(format!("{token} {message}\n").as_bytes())
        .is_err()
    {
        return false;
    }
    let mut reply = String::new();
    let _ = BufReader::new(&stream).read_line(&mut reply);
    reply.trim() == "ok"
}

/// The token and the message of one line sent to the endpoint. Only the
/// line's ending is framing: a path that ends in a space keeps it.
fn split_line(line: &str) -> Option<(&str, &str)> {
    line.trim_end_matches(['\n', '\r']).split_once(' ')
}

/// Listens for the next instance's message in a background thread and
/// gives it to `deliver`, which may run on any thread. Only a process that
/// read the token from the config folder is answered.
pub fn serve(cfg_dir: &Path, deliver: impl Fn(String) + Send + 'static) {
    let Ok(listener) = TcpListener::bind("127.0.0.1:0") else {
        return;
    };
    let Ok(addr) = listener.local_addr() else {
        return;
    };
    let token = fresh_token();
    if write_private(&endpoint_path(cfg_dir), &format!("{addr}\n{token}\n")).is_err() {
        return;
    }
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let Ok(mut stream) = stream else { continue };
            let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
            // One line, bounded: a join link is under 200 bytes, a path
            // from "Send with KeibiDrop" may be a few hundred.
            let mut line = String::new();
            if BufReader::new(&stream)
                .take(4096)
                .read_line(&mut line)
                .is_err()
            {
                continue;
            }
            let Some((got, message)) = split_line(&line) else {
                continue;
            };
            if got != token {
                continue;
            }
            let _ = stream.write_all(b"ok\n");
            deliver(message.to_string());
        }
    });
}

/// Hands every message to the running instance, in order; true when the
/// first one was answered (the rest ride the same endpoint).
pub fn hand_to_running_all(cfg_dir: &Path, messages: &[String]) -> bool {
    let mut answered = false;
    for (i, m) in messages.iter().enumerate() {
        let ok = hand_to_running(cfg_dir, m);
        if i == 0 {
            if !ok {
                return false;
            }
            answered = true;
        }
    }
    answered
}

// The lock of the instance that is starting: Explorer starts one process per
// selected item at once, and none finds an endpoint yet.
const LOCK_FILE: &str = "ui-lock";

fn lock_path(cfg_dir: &Path) -> PathBuf {
    cfg_dir.join(LOCK_FILE)
}

/// Takes the start lock, exclusively: true for the one process that may go
/// on and start the app, false for a process that found another one holding
/// it. The holder's pid is in the file for a human; the file is the lock.
pub fn claim_instance(cfg_dir: &Path) -> bool {
    let mut options = std::fs::OpenOptions::new();
    options.write(true).create_new(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    match options.open(lock_path(cfg_dir)) {
        Ok(mut f) => {
            let _ = f.write_all(std::process::id().to_string().as_bytes());
            true
        }
        Err(_) => false,
    }
}

/// A process that lost the lock: waits up to `wait` for the winner's
/// endpoint and hands its messages over. False when nobody listened in time.
pub fn wait_and_hand(cfg_dir: &Path, messages: &[String], wait: Duration) -> bool {
    let deadline = std::time::Instant::now() + wait;
    loop {
        if hand_to_running_all(cfg_dir, messages) {
            return true;
        }
        if std::time::Instant::now() >= deadline {
            return false;
        }
        std::thread::sleep(Duration::from_millis(100));
    }
}

/// The lock holder never listened (it died between the lock and the
/// endpoint): drops the stale lock and takes it. False when another process
/// took it first in the meantime.
pub fn reclaim_instance(cfg_dir: &Path) -> bool {
    let _ = std::fs::remove_file(lock_path(cfg_dir));
    claim_instance(cfg_dir)
}

/// Removes the endpoint file and the start lock: the app is about to exit,
/// and the instance it may spawn in its place must not hand itself to a
/// dying process, nor wait on its lock.
pub fn forget_endpoint(cfg_dir: &Path) {
    let _ = std::fs::remove_file(endpoint_path(cfg_dir));
    let _ = std::fs::remove_file(lock_path(cfg_dir));
}

// 128 bits from the standard library's per-process random hash keys, mixed
// with the clock. The file's permissions are the real fence; the token stops
// a stray local client that guessed the port from being answered.
fn fresh_token() -> String {
    use std::hash::{BuildHasher, Hasher};
    let a = std::collections::hash_map::RandomState::new()
        .build_hasher()
        .finish();
    let b = std::collections::hash_map::RandomState::new()
        .build_hasher()
        .finish();
    let nanos = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_nanos() as u64)
        .unwrap_or(0);
    format!(
        "{:016x}{:016x}",
        a ^ nanos.rotate_left(17),
        b ^ u64::from(std::process::id())
    )
}

fn write_private(path: &Path, text: &str) -> std::io::Result<()> {
    let mut options = std::fs::OpenOptions::new();
    options.write(true).create(true).truncate(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    let mut file = options.open(path)?;
    file.write_all(text.as_bytes())
}

// ---- macOS: the kAEGetURL Apple Event ------------------------------------

#[cfg(target_os = "macos")]
pub mod mac {
    use objc2::rc::Retained;
    use objc2::runtime::{AnyObject, NSObject};
    use objc2::{class, define_class, msg_send, sel, MainThreadMarker, MainThreadOnly};
    use objc2_foundation::{NSAppleEventDescriptor, NSAppleEventManager, NSString};
    use std::sync::OnceLock;

    // 'GURL': kInternetEventClass and kAEGetURL share the code.
    const GURL: u32 = 0x4755_524C;
    // '----': keyDirectObject, the parameter that holds the link.
    const KEY_DIRECT_OBJECT: u32 = 0x2D2D_2D2D;

    static DELIVER: OnceLock<Box<dyn Fn(String) + Send + Sync>> = OnceLock::new();

    define_class!(
        #[unsafe(super(NSObject))]
        #[thread_kind = MainThreadOnly]
        #[name = "KeibiDropURLHandler"]
        struct UrlHandler;

        impl UrlHandler {
            #[unsafe(method(handleGetURLEvent:withReplyEvent:))]
            fn handle_get_url(&self, event: &NSAppleEventDescriptor, _reply: &NSAppleEventDescriptor) {
                let url = event
                    .paramDescriptorForKeyword(KEY_DIRECT_OBJECT)
                    .and_then(|d| d.stringValue())
                    .map(|s| s.to_string());
                if let (Some(url), Some(deliver)) = (url, DELIVER.get()) {
                    deliver(format!("open {url}"));
                }
            }
        }
    );

    /// Installs the handler on the shared Apple Event manager. Runs on the
    /// main thread before the event loop, so the link that launched the app
    /// is caught as well as one that arrives while it runs.
    pub fn install(deliver: impl Fn(String) + Send + Sync + 'static) {
        let Some(mtm) = MainThreadMarker::new() else {
            return;
        };
        let _ = DELIVER.set(Box::new(deliver));
        let handler: Retained<UrlHandler> = unsafe { msg_send![mtm.alloc::<UrlHandler>(), init] };
        let manager = NSAppleEventManager::sharedAppleEventManager();
        let target: &AnyObject = &handler;
        unsafe {
            manager.setEventHandler_andSelector_forEventClass_andEventID(
                target,
                sel!(handleGetURLEvent:withReplyEvent:),
                GURL,
                GURL,
            );
        }
        // The manager keeps a weak reference; the handler lives as long as the
        // app.
        std::mem::forget(handler);
    }

    // ---- the Finder service "Send with KeibiDrop" ----

    static DELIVER_SEND: OnceLock<Box<dyn Fn(String) + Send + Sync>> = OnceLock::new();

    #[link(name = "AppKit", kind = "framework")]
    extern "C" {
        fn NSRegisterServicesProvider(provider: *mut AnyObject, port_name: *const NSString);
    }

    define_class!(
        #[unsafe(super(NSObject))]
        #[thread_kind = MainThreadOnly]
        #[name = "KeibiDropServicesProvider"]
        struct ServicesProvider;

        impl ServicesProvider {
            // The method the plist's NSMessage names. The pasteboard holds the
            // selected items as file URLs; each one goes to the same collector
            // as a `--send` path, so the dialog opens once with all of them.
            #[unsafe(method(sendWithKeibiDrop:userData:error:))]
            fn send_with_keibidrop(
                &self,
                pboard: &AnyObject,
                _user_data: Option<&NSString>,
                _error: *mut *mut NSString,
            ) {
                let Some(deliver) = DELIVER_SEND.get() else { return };
                let classes: Retained<AnyObject> =
                    unsafe { msg_send![class!(NSArray), arrayWithObject: class!(NSURL)] };
                let urls: Option<Retained<AnyObject>> = unsafe {
                    msg_send![pboard, readObjectsForClasses: &*classes, options: Option::<&AnyObject>::None]
                };
                let Some(urls) = urls else { return };
                let count: usize = unsafe { msg_send![&*urls, count] };
                for i in 0..count {
                    let url: Retained<AnyObject> = unsafe { msg_send![&*urls, objectAtIndex: i] };
                    let is_file: bool = unsafe { msg_send![&*url, isFileURL] };
                    if !is_file {
                        continue;
                    }
                    let path: Option<Retained<NSString>> = unsafe { msg_send![&*url, path] };
                    if let Some(path) = path {
                        deliver(format!("send {}", path));
                    }
                }
            }
        }
    );

    /// Registers the services provider under the plist's port name, on the
    /// main thread before the event loop; macOS starts the app for the
    /// service and waits for the reply, so the handler returns at once.
    pub fn install_services(deliver: impl Fn(String) + Send + Sync + 'static) {
        let Some(mtm) = MainThreadMarker::new() else {
            return;
        };
        let _ = DELIVER_SEND.set(Box::new(deliver));
        let provider: Retained<ServicesProvider> =
            unsafe { msg_send![mtm.alloc::<ServicesProvider>(), init] };
        let obj: &AnyObject = &provider;
        unsafe {
            NSRegisterServicesProvider(
                obj as *const AnyObject as *mut AnyObject,
                objc2_foundation::ns_string!("KeibiDrop"),
            );
        }
        std::mem::forget(provider);
    }

    // ---- Cmd+Q runs the app's own quit ----

    static DELIVER_QUIT: OnceLock<Box<dyn Fn(String) + Send + Sync>> = OnceLock::new();

    define_class!(
        #[unsafe(super(NSObject))]
        #[thread_kind = MainThreadOnly]
        #[name = "KeibiDropQuitHandler"]
        struct QuitHandler;

        impl QuitHandler {
            #[unsafe(method(keibidropQuit:))]
            fn quit(&self, _sender: Option<&AnyObject>) {
                if let Some(deliver) = DELIVER_QUIT.get() {
                    deliver("quit".to_string());
                }
            }
        }
    );

    /// Returns true once the item is rewired; false while the menu is not
    /// there yet (winit builds it as the app finishes launching), so the
    /// caller tries again a little later.
    pub fn hook_quit(deliver: impl Fn(String) + Send + Sync + 'static) -> bool {
        let Some(mtm) = MainThreadMarker::new() else {
            return true;
        };
        let _ = DELIVER_QUIT.set(Box::new(deliver));
        let mut rewired = false;
        let handler: Retained<QuitHandler> = unsafe { msg_send![mtm.alloc::<QuitHandler>(), init] };
        unsafe {
            let app: Option<Retained<AnyObject>> =
                msg_send![class!(NSApplication), sharedApplication];
            let Some(app) = app else { return false };
            let menu: Option<Retained<AnyObject>> = msg_send![&*app, mainMenu];
            let Some(menu) = menu else { return false };
            let items: isize = msg_send![&*menu, numberOfItems];
            if items == 0 {
                return false;
            }
            let first: Retained<AnyObject> = msg_send![&*menu, itemAtIndex: 0isize];
            let submenu: Option<Retained<AnyObject>> = msg_send![&*first, submenu];
            let Some(submenu) = submenu else { return false };
            let count: isize = msg_send![&*submenu, numberOfItems];
            let target: &AnyObject = &handler;
            for i in 0..count {
                let item: Retained<AnyObject> = msg_send![&*submenu, itemAtIndex: i];
                let action: Option<objc2::runtime::Sel> = msg_send![&*item, action];
                if action == Some(sel!(terminate:)) {
                    let _: () = msg_send![&*item, setTarget: target];
                    let _: () = msg_send![&*item, setAction: sel!(keibidropQuit:)];
                    rewired = true;
                }
            }
        }
        if rewired {
            println!("Cmd+Q runs the app's own quit.");
            std::mem::forget(handler);
        }
        rewired
    }
}

// ---- the end of the session (Windows) -------------------------------------

// The Win32 messages that end a session, as numbers, so the decision below
// has a unit test on every platform: the question, the end, and the flag an
// installer's Restart Manager sets on both.
#[cfg(any(target_os = "windows", test))]
const WM_QUERYENDSESSION: u32 = 0x0011;
#[cfg(any(target_os = "windows", test))]
const WM_ENDSESSION: u32 = 0x0016;
#[cfg(any(target_os = "windows", test))]
const ENDSESSION_CLOSEAPP: isize = 0x0001;

/// What a window message about the session's end asks of the app: `Some`
/// with who asks when the app must quit now, `None` for the question (which
/// is answered "yes" by the window) and for an end that was called off.
#[cfg(any(target_os = "windows", test))]
pub fn session_end_request(msg: u32, wparam: usize, lparam: isize) -> Option<&'static str> {
    if msg != WM_ENDSESSION || wparam == 0 {
        return None;
    }
    Some(if lparam & ENDSESSION_CLOSEAPP != 0 {
        "an installer"
    } else {
        "a logoff or shutdown"
    })
}

#[cfg(target_os = "windows")]
pub mod win {
    //! An installer upgrade and a logoff send WM_QUERYENDSESSION and
    //! WM_ENDSESSION, which winit answers without quitting. This hidden window
    //! says yes, hands "quit" to the UI thread and ends the process.
    use super::session_end_request;
    use std::sync::OnceLock;
    use std::time::Duration;
    use windows_sys::Win32::Foundation::{HWND, LPARAM, LRESULT, WPARAM};
    use windows_sys::Win32::System::LibraryLoader::GetModuleHandleW;
    use windows_sys::Win32::UI::WindowsAndMessaging::{
        CreateWindowExW, DefWindowProcW, DispatchMessageW, GetMessageW, RegisterClassW,
        TranslateMessage, CW_USEDEFAULT, MSG, WNDCLASSW, WS_OVERLAPPED,
    };

    static DELIVER_QUIT: OnceLock<Box<dyn Fn(String) + Send + Sync>> = OnceLock::new();

    /// How long the end of the session waits for the UI thread's quit before
    /// the process leaves on its own: Windows gives a few seconds after
    /// WM_ENDSESSION.
    const QUIT_GRACE: Duration = Duration::from_secs(20);

    fn wide(s: &str) -> Vec<u16> {
        s.encode_utf16().chain(std::iter::once(0)).collect()
    }

    unsafe extern "system" fn session_proc(
        hwnd: HWND,
        msg: u32,
        wparam: WPARAM,
        lparam: LPARAM,
    ) -> LRESULT {
        if msg == super::WM_QUERYENDSESSION {
            // Yes, the session may end; the work happens on WM_ENDSESSION.
            return 1;
        }
        if let Some(who) = session_end_request(msg, wparam, lparam) {
            println!("Windows asks KeibiDrop to close ({who}): quitting.");
            if let Some(deliver) = DELIVER_QUIT.get() {
                deliver("quit".to_string());
            }
            // The UI thread unmounts, disconnects, stops the engine and ends
            // the event loop; main returns and the process exits. Should that
            // hang, leave anyway.
            std::thread::sleep(QUIT_GRACE);
            println!(
                "The quit did not finish in {} s; leaving.",
                QUIT_GRACE.as_secs()
            );
            std::process::exit(0);
        }
        unsafe { DefWindowProcW(hwnd, msg, wparam, lparam) }
    }

    /// Creates the window on a thread of its own, which pumps its messages
    /// for the life of the process; `deliver` takes "quit" from that thread
    /// when the session ends.
    pub fn install_session_end(deliver: impl Fn(String) + Send + Sync + 'static) {
        let _ = DELIVER_QUIT.set(Box::new(deliver));
        let spawned = std::thread::Builder::new()
            .name("session-end".into())
            .spawn(|| {
                let class = wide("KeibiDropSessionEnd");
                let title = wide("KeibiDrop");
                let hwnd = unsafe {
                    let instance = GetModuleHandleW(std::ptr::null());
                    let wc = WNDCLASSW {
                        style: 0,
                        lpfnWndProc: Some(session_proc),
                        cbClsExtra: 0,
                        cbWndExtra: 0,
                        hInstance: instance,
                        hIcon: 0,
                        hCursor: 0,
                        hbrBackground: 0,
                        lpszMenuName: std::ptr::null(),
                        lpszClassName: class.as_ptr(),
                    };
                    if RegisterClassW(&wc) == 0 {
                        0
                    } else {
                        // Top-level (no parent) and never shown: the Restart
                        // Manager walks the process's top-level windows, and
                        // a message-only window is not among them.
                        CreateWindowExW(
                            0,
                            class.as_ptr(),
                            title.as_ptr(),
                            WS_OVERLAPPED,
                            CW_USEDEFAULT,
                            CW_USEDEFAULT,
                            CW_USEDEFAULT,
                            CW_USEDEFAULT,
                            0,
                            0,
                            instance,
                            std::ptr::null(),
                        )
                    }
                };
                if hwnd == 0 {
                    println!("No session-end window: an installer cannot close the app by itself.");
                    return;
                }
                unsafe {
                    let mut msg: MSG = std::mem::zeroed();
                    while GetMessageW(&mut msg, 0, 0, 0) > 0 {
                        TranslateMessage(&msg);
                        DispatchMessageW(&msg);
                    }
                }
            });
        if spawned.is_err() {
            println!("No session-end thread: an installer cannot close the app by itself.");
        }
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn the_end_of_the_session_asks_for_the_quit_and_names_who_asks() {
        use super::{session_end_request, WM_ENDSESSION, WM_QUERYENDSESSION};
        // The question is not the quit; the window answers it yes.
        assert_eq!(session_end_request(WM_QUERYENDSESSION, 0, 0), None);
        assert_eq!(session_end_request(WM_QUERYENDSESSION, 0, 1), None);
        // An end that was called off (wParam FALSE) changes nothing.
        assert_eq!(session_end_request(WM_ENDSESSION, 0, 1), None);
        // The Restart Manager (an installer) sets ENDSESSION_CLOSEAPP.
        assert_eq!(
            session_end_request(WM_ENDSESSION, 1, 1),
            Some("an installer")
        );
        // A logoff or shutdown does not; the other flags do not matter.
        assert_eq!(
            session_end_request(WM_ENDSESSION, 1, 0),
            Some("a logoff or shutdown")
        );
        assert_eq!(
            session_end_request(WM_ENDSESSION, 1, -0x8000_0000),
            Some("a logoff or shutdown")
        );
        // Any other message is not about the session.
        assert_eq!(session_end_request(0x0010, 1, 1), None);
    }

    use super::parse_join_link;

    const CODE: &str =
        "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_AbCdEfGhIj";

    #[test]
    fn the_three_forms_pass_on_either_scheme() {
        assert_eq!(CODE.len(), 86);
        assert_eq!(
            parse_join_link(&format!("kd://join/{CODE}")).as_deref(),
            Some(CODE)
        );
        assert_eq!(
            parse_join_link(&format!("keibidrop://join/{CODE}")).as_deref(),
            Some(CODE)
        );
        assert_eq!(
            parse_join_link(&format!("KD://join/{CODE}/")).as_deref(),
            Some(CODE)
        );
        assert_eq!(
            parse_join_link("kd://join/i=AbCdEfGhIjKlMnOpQrSt-_").as_deref(),
            Some("i=AbCdEfGhIjKlMnOpQrSt-_")
        );
        assert_eq!(
            parse_join_link("kd://join/K7F3-Q9ZD").as_deref(),
            Some("K7F3-Q9ZD")
        );
        assert_eq!(
            parse_join_link("kd://join/K7F3Q9ZD").as_deref(),
            Some("K7F3Q9ZD")
        );
    }

    #[test]
    fn everything_else_is_dropped() {
        for bad in [
            "https://keibidrop.com/join.html#abc",
            "kd://contact/K7F3-Q9ZD",
            "kd://join",
            "kd://join/",
            "kd://join/K7F3-Q9Z",
            "kd://join/K7F3-Q9ZD/extra",
            "kd://join/i=tooshort",
            "kd://join/i=AbCdEfGhIjKlMnOpQrSt-_?x=1",
            "kd://join/K7F3 Q9ZD",
            "kd:join/K7F3-Q9ZD",
            "file:///etc/passwd",
            "",
        ] {
            assert_eq!(parse_join_link(bad), None, "{bad:?}");
        }
        let too_long = format!("kd://join/{}", "A".repeat(300));
        assert_eq!(parse_join_link(&too_long), None);
        let wrong_byte = format!("kd://join/{}+", &CODE[..85]);
        assert_eq!(parse_join_link(&wrong_byte), None);
    }

    // Only the line ending is framing: a path that ends in a space keeps it,
    // and a line from Windows (CRLF) reads the same.
    #[test]
    fn the_endpoint_keeps_a_path_that_ends_in_a_space() {
        use super::split_line;
        assert_eq!(
            split_line("tok send /home/u/notes \n"),
            Some(("tok", "send /home/u/notes "))
        );
        assert_eq!(split_line("tok show\r\n"), Some(("tok", "show")));
        assert_eq!(split_line("tok\n"), None);
    }
}
