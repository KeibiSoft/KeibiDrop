mod bindings;
mod login_item;
mod notify;
#[cfg(any(target_os = "macos", target_os = "windows"))]
mod tray;
mod urlopen;

use copypasta::{ClipboardContext, ClipboardProvider};
use serde::Deserialize;

use env;
use std::collections::HashMap;
use std::ffi::{CStr, CString};
use std::path::Path;
use std::process::Command;
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};

use keibidrop_rust::answer::{Answer, Queue, Waiting, NOT_WAITING};
use keibidrop_rust::dial::{Dial, Show};
use keibidrop_rust::*; // ui.slint components (MainWindow), compiled in lib.rs
use slint::winit_030::WinitWindowAccessor;
#[allow(deprecated)]
use slint::winit_030::WinitWindowEventResult;

// The engine builds the link, in pkg/logic/common. This file held its own copy
// of the address and it pointed at a page the site does not serve.
fn invite_link(code: &str) -> String {
    let c_code = match CString::new(code) {
        Ok(c) => c,
        Err(_) => return String::new(),
    };
    unsafe {
        let p = bindings::KD_InviteLink(c_code.as_ptr() as *mut i8);
        if p.is_null() {
            return String::new();
        }
        let link = CStr::from_ptr(p).to_string_lossy().to_string();
        libc::free(p as *mut libc::c_void);
        link
    }
}

/// An invite of this device (common.Invite), the fields shown.
#[derive(Deserialize, Default, Clone)]
struct Invite {
    #[serde(default)]
    id: String,
    #[serde(default)]
    form: String,
    #[serde(default)]
    code: String,
    #[serde(default)]
    invite_link: String,
    #[serde(default)]
    expires_at: String,
    #[serde(default)]
    note: String,
}

impl Invite {
    /// What the person sends: the code or the link.
    fn text(&self) -> &str {
        if self.form == "code" {
            &self.code
        } else {
            &self.invite_link
        }
    }

    /// When it stops working. A code lasts minutes, so its day says nothing.
    fn until(&self) -> String {
        let when = short_time(&self.expires_at);
        match (self.form.as_str(), when.split_once(' ')) {
            ("code", Some((_, time))) => time.to_string(),
            _ => when,
        }
    }
}

/// Makes the invite and keeps who it is for. The engine closes the one before,
/// and starts its wait for the answer. Err holds the engine's error.
fn invite_create(form: &str, trust: &str, note: &str) -> Result<Invite, String> {
    let (Ok(f), Ok(t)) = (CString::new(form), CString::new(trust)) else {
        return Err(String::new());
    };
    let made: Option<Invite> = unsafe {
        c_json(bindings::KD_InviteCreate(
            f.as_ptr() as *mut i8,
            t.as_ptr() as *mut i8,
        ))
    };
    let made = made.ok_or_else(get_last_error_raw)?;
    invite_note(&made.id, note);
    Ok(made)
}

/// Keeps who the open invite is for, on this device only.
fn invite_note(id: &str, note: &str) {
    if let (Ok(i), Ok(n)) = (CString::new(id), CString::new(note.trim())) {
        unsafe { bindings::KD_InviteSetNote(i.as_ptr() as *mut i8, n.as_ptr() as *mut i8) };
    }
}

/// Puts the open invite on the first screen, or clears it: made, answered,
/// expired, or kept from the last run. The note field is the person's while the
/// same invite stays open.
fn show_open_invite(app: &MainWindow) {
    let open: Vec<Invite> = unsafe { c_json(bindings::KD_OpenInvites()) }.unwrap_or_default();
    let inv = open.into_iter().next().unwrap_or_default();
    if app.get_add_id() == inv.id.as_str() {
        return;
    }
    app.set_add_id(inv.id.as_str().into());
    app.set_add_form(inv.form.as_str().into());
    app.set_add_text(inv.text().into());
    app.set_add_expires(inv.until().into());
    app.set_add_for(inv.note.as_str().into());
}

/// The name a friend sees: the one the person gave, else the computer's.
fn own_name() -> String {
    let read = |p: *mut std::os::raw::c_char| {
        if p.is_null() {
            return String::new();
        }
        unsafe { CStr::from_ptr(p) }.to_string_lossy().to_string()
    };
    let given = read(unsafe { bindings::KD_GetName() });
    if given.is_empty() {
        read(unsafe { bindings::KD_DefaultDeviceName() })
    } else {
        given
    }
}

/// Saves the name on the first screen before a friend is told it.
fn save_own_name(name: &str) {
    let Ok(c) = CString::new(name.trim()) else {
        return;
    };
    unsafe {
        let p = bindings::KD_GetName();
        if p.is_null() || CStr::from_ptr(p) != c.as_c_str() {
            bindings::KD_SetName(c.as_ptr() as *mut i8);
        }
    }
}

/// "2026-12-09T20:55:01.5+02:00" becomes "2026-12-09 20:55".
fn short_time(rfc3339: &str) -> String {
    match (rfc3339.get(..10), rfc3339.get(11..16)) {
        (Some(day), Some(time)) => format!("{day} {time}"),
        _ => rfc3339.to_string(),
    }
}

/// Whether an engine event ends the session, so the UI closes it, tells the peer
/// to disconnect and returns to the connect screen.
///
/// A lost heartbeat does not. The engine starts a reconnect the moment it
/// reports one, and ending the session here kills that reconnect and takes the
/// peer down too. Found in the cold install test of 2026-09-15: a healthy
/// session died 12 seconds after connecting, both sides, with "Connection lost"
/// on screen while reconnect attempt 1 of 10 was still in flight. The engine
/// now calls this "reconnecting:health_timeout"; the old name is refused here
/// as well, so an older engine cannot trigger it either.
fn event_ends_the_session(evt: &str) -> bool {
    if evt == "peer_disconnected:health_timeout" {
        return false;
    }
    evt.starts_with("peer_disconnected:") || evt.starts_with("gave_up:")
}

/// The notice after a session: who ended it, and in Teleport mode where the
/// friend's files are now. The engine keeps them for the same friend and drops
/// them for another one (teleport_switched).
fn session_ended_text(friend_left: bool, teleport: bool) -> &'static str {
    match (friend_left, teleport) {
        (true, true) => {
            "Your friend disconnected. Their files stay in Teleport until you connect with someone else."
        }
        (true, false) => "Your friend disconnected.",
        (false, true) => {
            "Disconnected. Your friend's files stay in Teleport until you connect with someone else."
        }
        (false, false) => "",
    }
}

fn walkdir(dir: &Path) -> Vec<std::path::PathBuf> {
    let mut files = Vec::new();
    if let Ok(entries) = std::fs::read_dir(dir) {
        for entry in entries.flatten() {
            let p = entry.path();
            // The entry's own type, not its target's: a link to a folder
            // above would walk forever.
            if entry.file_type().is_ok_and(|t| t.is_dir()) {
                files.extend(walkdir(&p));
            } else {
                files.push(p);
            }
        }
    }
    files
}

/// Hidden by its own name or by its path: ".DS_Store" inside a folder too.
fn is_hidden_path(path: &str) -> bool {
    is_hidden_file(path) || path.rsplit('/').next().is_some_and(is_hidden_file)
}

/// `path` under `base`, with "/" between its parts on every platform.
fn slash_rel(path: &Path, base: &Path) -> Option<String> {
    let rel = path.strip_prefix(base).ok()?;
    Some(
        rel.iter()
            .map(|c| c.to_string_lossy())
            .collect::<Vec<_>>()
            .join("/"),
    )
}

/// Returns true if a filename should be hidden from the UI.
fn is_hidden_file(name: &str) -> bool {
    name.starts_with('.')
        || name == ".fsuuid"
        || name == ".DS_Store"
        || name == "Thumbs.db"
        || name.contains(".fuse_hidden")
        || name.contains("/.fseventsd")
        || name.ends_with(".kdbitmap")
}

/// Per-file download state tracked on the Rust side.
struct DownloadInfo {
    downloading: bool,
    saved: bool,
    paused: bool,
}

/// Determine file type category from filename extension.
fn file_type_from_name(name: &str) -> &'static str {
    let lower = name.to_lowercase();
    if let Some(ext) = lower.rsplit('.').next() {
        match ext {
            "pdf" => "pdf",
            "png" | "jpg" | "jpeg" | "gif" | "bmp" | "webp" | "svg" | "ico" | "tiff" => "image",
            "mp4" | "mov" | "avi" | "mkv" | "wmv" | "flv" | "webm" | "m4v" => "video",
            "mp3" | "wav" | "flac" | "aac" | "ogg" | "m4a" | "wma" => "audio",
            "rs" | "go" | "py" | "js" | "ts" | "c" | "cpp" | "h" | "java" | "rb" | "sh"
            | "toml" | "yaml" | "yml" | "json" | "xml" | "html" | "css" => "code",
            "zip" | "tar" | "gz" | "bz2" | "xz" | "7z" | "rar" | "dmg" | "iso" => "archive",
            "txt" | "md" | "log" | "csv" | "rtf" => "text",
            _ => "other",
        }
    } else {
        "other"
    }
}

/// Scan the save folder and return a list of FileInfo for the saved files browser.
fn scan_save_folder(save_path: &str, current_folder: &str) -> Vec<FileInfo> {
    let base = Path::new(save_path);
    if !base.exists() {
        return Vec::new();
    }

    let all_files = walkdir(base);
    let mut files: Vec<FileInfo> = Vec::new();
    let mut seen_folders: std::collections::HashSet<String> = std::collections::HashSet::new();
    // "/" between parts on every platform, as in the peer's names: the
    // grouping below splits on it, and Windows gives "\".
    let rels: Vec<Option<String>> = all_files.iter().map(|p| slash_rel(p, base)).collect();

    for (path, rel) in all_files.iter().zip(&rels) {
        let Some(rel) = rel.clone() else { continue };

        if is_hidden_path(&rel) {
            continue;
        }

        let relative = if current_folder.is_empty() {
            rel.clone()
        } else if let Some(stripped) = rel.strip_prefix(&format!("{}/", current_folder)) {
            stripped.to_string()
        } else {
            continue;
        };

        if let Some(slash_pos) = relative.find('/') {
            let subfolder = &relative[..slash_pos];
            let full_folder = if current_folder.is_empty() {
                subfolder.to_string()
            } else {
                format!("{}/{}", current_folder, subfolder)
            };
            if seen_folders.insert(full_folder.clone()) {
                let prefix = format!("{}/", full_folder);
                let child_count = rels
                    .iter()
                    .flatten()
                    .filter(|r| r.starts_with(&prefix))
                    .count();
                files.push(FileInfo {
                    name: slint::SharedString::from(subfolder),
                    label: slint::SharedString::from(subfolder),
                    size_bytes: child_count as i32,
                    downloading: false,
                    uploading: false,
                    progress: 1.0,
                    saved: true,
                    paused: false,
                    file_type: slint::SharedString::from("folder"),
                    is_local: true,
                    viewable: false,
                });
            }
            continue;
        }

        let size = std::fs::metadata(path).map(|m| m.len() as i32).unwrap_or(0);
        let ftype = file_type_from_name(&relative);

        files.push(FileInfo {
            name: slint::SharedString::from(rel.as_str()),
            label: slint::SharedString::from(relative.as_str()),
            size_bytes: size,
            downloading: false,
            uploading: false,
            progress: 1.0,
            saved: true,
            paused: false,
            file_type: slint::SharedString::from(ftype),
            is_local: true,
            viewable: false,
        });
    }

    files
}

/// Push a scanned file list to the saved_file_list UI property.
/// Called from Slint callbacks (already on the event loop).
fn refresh_saved_files(weak: &slint::Weak<MainWindow>, save_path: &str, folder: &str) {
    let files = scan_save_folder(save_path, folder);
    if let Some(app) = weak.upgrade() {
        let model = std::rc::Rc::new(slint::VecModel::from(files));
        app.set_saved_file_list(slint::ModelRc::from(model));
    }
}

/// The bridge's escaping for list lines (rustbridge/filelist.go listEscape):
/// a name stays inside one tab-separated field of one line.
fn list_escape(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for c in s.chars() {
        match c {
            '\\' => out.push_str("\\\\"),
            '\t' => out.push_str("\\t"),
            '\n' => out.push_str("\\n"),
            _ => out.push(c),
        }
    }
    out
}

fn list_unescape(s: &str) -> String {
    if !s.contains('\\') {
        return s.to_string();
    }
    let mut out = String::with_capacity(s.len());
    let mut chars = s.chars();
    while let Some(c) = chars.next() {
        if c != '\\' {
            out.push(c);
            continue;
        }
        match chars.next() {
            Some('t') => out.push('\t'),
            Some('n') => out.push('\n'),
            Some(other) => out.push(other),
            None => out.push('\\'),
        }
    }
    out
}

/// Both file lists in one call (KD_ListAllFiles): the peer's files with their
/// sizes, then ours, names without a leading "/", hidden files left out.
unsafe fn read_all_files() -> (Vec<(String, i64)>, Vec<String>) {
    let ptr = bindings::KD_ListAllFiles();
    if ptr.is_null() {
        return (Vec::new(), Vec::new());
    }
    let text = CStr::from_ptr(ptr).to_string_lossy().into_owned();
    libc::free(ptr as *mut libc::c_void);
    let mut remote = Vec::new();
    let mut local = Vec::new();
    for line in text.lines() {
        let mut parts = line.splitn(3, '\t');
        let (Some(tag), Some(size), Some(name)) = (parts.next(), parts.next(), parts.next()) else {
            continue;
        };
        let name = list_unescape(name).trim_start_matches('/').to_string();
        if is_hidden_path(&name) {
            continue;
        }
        match tag {
            "R" => remote.push((name, size.parse().unwrap_or(0))),
            "L" => local.push(name),
            _ => {}
        }
    }
    (remote, local)
}

/// Start a background thread that polls Go for file list updates and pushes to Slint model.
fn start_file_watcher(
    running: Arc<AtomicBool>,
    weak: slint::Weak<MainWindow>,
    downloads: Arc<Mutex<HashMap<String, DownloadInfo>>>,
    save_path: String,
    current_folder: Arc<Mutex<String>>,
) {
    std::thread::spawn(move || {
        // The list as last pushed to the UI. None until the first push, so a
        // new session always replaces the previous session's cards.
        let mut last_pushed: Option<Vec<FileInfo>> = None;
        // Both lists as last read, and the engine's list-write count, folder
        // and download counts they were grouped for: a poll with all of them
        // unchanged and nothing downloading does no work.
        let mut all_names: Vec<(String, i64)> = Vec::new();
        let mut local_names: Vec<String> = Vec::new();
        let mut read_at: Option<u64> = None;
        let mut grouped_for: Option<(u64, String, [usize; 4])> = None;
        // Whether a file the session does not track is in the save folder, as
        // (half download with a .kdbitmap, file): checked once per file per
        // read of the lists and every 30 s, not twice per file per poll.
        let mut on_disk: HashMap<String, (bool, bool)> = HashMap::new();
        let mut on_disk_since = std::time::Instant::now();
        // FileWatcher running
        while running.load(Ordering::Relaxed) {
            std::thread::sleep(std::time::Duration::from_millis(500));

            // Event polling is handled by a dedicated Slint Timer (see main).
            // This thread only updates the file list.
            unsafe {
                let writes = bindings::KD_FileListStamp() as u64;
                let folder = current_folder.lock().unwrap().clone();
                if read_at != Some(writes) {
                    (all_names, local_names) = read_all_files();
                    read_at = Some(writes);
                    on_disk.clear();
                    on_disk_since = std::time::Instant::now();
                }
                let recheck = on_disk_since.elapsed() >= std::time::Duration::from_secs(30);
                if recheck {
                    on_disk.clear();
                    on_disk_since = std::time::Instant::now();
                }
                let dl = downloads.lock().unwrap();
                // Downloads by state; while one runs, its percent moves every poll.
                let mut dl_counts = [dl.len(), 0, 0, 0];
                for info in dl.values() {
                    dl_counts[1] += info.downloading as usize;
                    dl_counts[2] += info.paused as usize;
                    dl_counts[3] += info.saved as usize;
                }
                let state = (writes, folder.clone(), dl_counts);
                if !recheck && dl_counts[1] == 0 && grouped_for.as_ref() == Some(&state) {
                    continue;
                }
                grouped_for = Some(state);

                // Group by current folder: show items at this level,
                // collapse subdirectories into folder cards
                let mut files: Vec<FileInfo> = Vec::new();
                let mut seen_folders: std::collections::HashSet<String> =
                    std::collections::HashSet::new();

                for (name, size) in all_names.iter() {
                    let name = name.clone();
                    let size = *size;
                    let relative = if folder.is_empty() {
                        name.clone()
                    } else if let Some(stripped) = name.strip_prefix(&format!("{}/", folder)) {
                        stripped.to_string()
                    } else {
                        continue; // not in current folder
                    };

                    if let Some(slash_pos) = relative.find('/') {
                        // This file is in a subfolder. Show the subfolder as a folder card.
                        let subfolder = &relative[..slash_pos];
                        let full_folder = if folder.is_empty() {
                            subfolder.to_string()
                        } else {
                            format!("{}/{}", folder, subfolder)
                        };
                        if seen_folders.insert(full_folder.clone()) {
                            // Count files in this subfolder
                            let child_count = all_names
                                .iter()
                                .filter(|(n, _)| n.starts_with(&format!("{}/", full_folder)))
                                .count();
                            files.push(FileInfo {
                                name: slint::SharedString::from(subfolder),
                                label: slint::SharedString::from(subfolder),
                                size_bytes: child_count as i32,
                                downloading: false,
                                uploading: false,
                                progress: 0.0,
                                saved: false,
                                paused: false,
                                file_type: slint::SharedString::from("folder"),
                                is_local: false,
                                viewable: false,
                            });
                        }
                        continue;
                    }

                    // Regular file at this level
                    let ftype = file_type_from_name(&relative);

                    // Check download state
                    let (downloading, progress, saved, paused) = if let Some(info) = dl.get(&name) {
                        if info.downloading {
                            // Progress from the chunk bitmap, not on-disk size: the
                            // destination file is pre-allocated to full size, so size
                            // would read 100% for the entire transfer.
                            let c_name = CString::new(name.clone()).unwrap();
                            let prog = bindings::KD_GetDownloadProgress(c_name.as_ptr() as *mut i8);
                            let p = if prog >= 0 { prog as f32 / 100.0 } else { 0.0 };
                            (true, p, false, false)
                        } else if info.paused {
                            // Paused: show progress from bitmap via FFI
                            let c_name = CString::new(name.clone()).unwrap();
                            let prog = bindings::KD_GetDownloadProgress(c_name.as_ptr() as *mut i8);
                            let p = if prog >= 0 { prog as f32 / 100.0 } else { 0.0 };
                            (false, p, false, true)
                        } else {
                            (false, if info.saved { 1.0 } else { 0.0 }, info.saved, false)
                        }
                    } else {
                        // Not tracked in-session. A leftover ".kdbitmap" sidecar means
                        // an incomplete download (e.g. from a previous run), not saved.
                        let (partial, already_saved) =
                            *on_disk.entry(name.clone()).or_insert_with(|| {
                                let local = format!("{}/{}", save_path, name);
                                (
                                    Path::new(&format!("{}.kdbitmap", local)).exists(),
                                    Path::new(&local).exists(),
                                )
                            });
                        if partial {
                            let c_name = CString::new(name.clone()).unwrap();
                            let prog = bindings::KD_GetDownloadProgress(c_name.as_ptr() as *mut i8);
                            let p = if prog >= 0 { prog as f32 / 100.0 } else { 0.0 };
                            (false, p, false, false)
                        } else {
                            (
                                false,
                                if already_saved { 1.0 } else { 0.0 },
                                already_saved,
                                false,
                            )
                        }
                    };

                    files.push(FileInfo {
                        name: slint::SharedString::from(&name),
                        label: slint::SharedString::from(&relative),
                        size_bytes: size as i32,
                        downloading,
                        uploading: false, // TODO: wire from Go events
                        progress,
                        saved,
                        paused,
                        file_type: slint::SharedString::from(ftype),
                        is_local: false,
                        viewable: false,
                    });
                }

                // Also include local files (files I shared), shown as already
                // saved. A set of the cards so far: comparing each of 12k files
                // with every card was quadratic.
                let mut taken: std::collections::HashSet<String> =
                    files.iter().map(|f| f.name.to_string()).collect();
                for lname in &local_names {
                    let relative = if folder.is_empty() {
                        lname.clone()
                    } else if let Some(stripped) = lname.strip_prefix(&format!("{}/", folder)) {
                        stripped.to_string()
                    } else {
                        continue;
                    };

                    if let Some(slash_pos) = relative.find('/') {
                        let subfolder = &relative[..slash_pos];
                        let full_folder = if folder.is_empty() {
                            subfolder.to_string()
                        } else {
                            format!("{}/{}", folder, subfolder)
                        };
                        if seen_folders.insert(full_folder.clone()) {
                            let child_count = local_names
                                .iter()
                                .filter(|n| n.starts_with(&format!("{}/", full_folder)))
                                .count();
                            if taken.insert(subfolder.to_string()) {
                                files.push(FileInfo {
                                    name: slint::SharedString::from(subfolder),
                                    label: slint::SharedString::from(subfolder),
                                    size_bytes: child_count as i32,
                                    downloading: false,
                                    uploading: false,
                                    progress: 0.0,
                                    saved: true,
                                    paused: false,
                                    file_type: slint::SharedString::from("folder"),
                                    is_local: true,
                                    viewable: false,
                                });
                            }
                        }
                        continue;
                    }

                    // Skip if already in remote list. Cards carry the full name, as
                    // the peer's do: Open and X look it up (the bare name inside a
                    // folder matched nothing).
                    if !taken.insert(lname.clone()) {
                        continue;
                    }
                    let ftype = file_type_from_name(&relative);
                    files.push(FileInfo {
                        name: slint::SharedString::from(lname.as_str()),
                        label: slint::SharedString::from(relative.as_str()),
                        size_bytes: 0,
                        downloading: false,
                        uploading: false,
                        progress: 1.0,
                        saved: true,
                        paused: false,
                        file_type: slint::SharedString::from(ftype),
                        is_local: true,
                        viewable: false,
                    });
                }

                let any_dl = files.iter().any(|f| f.downloading);
                drop(dl);

                // Push only what changed: a push rebuilds every card, and the
                // unconditional push redrew the whole grid twice a second with
                // nothing moving. A burst of announcements still lands as one
                // push per tick, which is the batching the grid needs.
                if last_pushed.as_ref() == Some(&files) {
                    continue;
                }
                last_pushed = Some(files.clone());

                // Push to UI (build VecModel on UI thread since Rc is not Send)
                let weak_clone = weak.clone();
                let _ = slint::invoke_from_event_loop(move || {
                    if let Some(app) = weak_clone.upgrade() {
                        sync_file_list(&app, files);
                        app.set_any_downloading(any_dl);
                    }
                });
            }
        }
        // FileWatcher stopped
    });
}

/// Check if FUSE is present on the system (mirrors Go's checkfuse.IsFUSEPresent)
fn is_fuse_present() -> bool {
    #[cfg(target_os = "macos")]
    {
        // Both halves of macFUSE: the library cgofuse loads and the file system
        // bundle. A half-removed macFUSE keeps the bundle, and then every mount
        // fails.
        Path::new("/usr/local/lib/libfuse.2.dylib").exists()
            && Path::new("/Library/Filesystems/macfuse.fs").exists()
    }
    #[cfg(target_os = "linux")]
    {
        Path::new("/lib/x86_64-linux-gnu/libfuse.so.2").exists()
            || Path::new("/usr/lib/libfuse.so").exists()
            || Path::new("/usr/lib/x86_64-linux-gnu/libfuse3.so").exists()
    }
    #[cfg(target_os = "windows")]
    {
        // WinFSP may not register in System32; check the install dir too.
        Path::new(r"C:\Windows\System32\winfsp-x64.dll").exists()
            || Path::new(r"C:\Program Files (x86)\WinFsp\bin\winfsp-x64.dll").exists()
            || Path::new(r"C:\Program Files\WinFsp\bin\winfsp-x64.dll").exists()
            || Path::new(r"C:\Program Files (x86)\WinFsp\bin\winfsp-a64.dll").exists()
    }
    #[cfg(not(any(target_os = "macos", target_os = "linux", target_os = "windows")))]
    {
        false
    }
}

/// The raw last error from the Go layer, without the connect-flow rewording.
fn get_last_error_raw() -> String {
    unsafe {
        let ptr = bindings::KD_GetLastErrorAndClear();
        if ptr.is_null() {
            "unknown error".to_string()
        } else {
            CStr::from_ptr(ptr).to_string_lossy().to_string()
        }
    }
}

/// One plain sentence for a failed engine start, naming the usual causes.
fn engine_start_message(raw: &str) -> String {
    // The engine stops rather than go on under a temporary code: say first that
    // the person's own data is still there.
    if let Some(cause) = raw.strip_prefix("identity_unusable:") {
        if cause.contains("passphrase required") {
            return "Your code and contacts are protected with a passphrase, and this app cannot ask for it yet. Start KeibiDrop with the kd command instead.".to_string();
        }
        if cause.contains("keychain") {
            return format!(
                "KeibiDrop could not read its key from this computer's password store. Press Retry and allow it. Your code and contacts are still saved. ({})",
                cause
            );
        }
        return format!(
            "KeibiDrop could not open your saved code and contacts. They are still on this computer, and nothing was replaced. ({})",
            cause
        );
    }
    if let Some(cause) = raw.strip_prefix("settings_unreadable:") {
        return format!(
            "KeibiDrop could not read its settings file. Correct the line named here, or delete the file to start with the default settings, then press Retry. ({})",
            cause
        );
    }
    let lower = raw.to_lowercase();
    if lower.contains("address already in use") {
        return format!(
            "A network port is already taken ({}). Another copy of KeibiDrop is probably running on this computer. Close it, then press Retry.",
            raw
        );
    }
    if lower.contains("fuse") || lower.contains("winfsp") {
        return format!(
            "Teleport is not ready ({}). Install macFUSE or WinFsp, or turn off Teleport, then press Retry.",
            raw
        );
    }
    format!(
        "The engine did not start ({}). Press Retry, or Quit and open KeibiDrop again.",
        raw
    )
}

/// "12.3 MB/s in, 0.4 MB/s out", or empty while the link is idle.
fn throughput_label(recv_bps: u64, sent_bps: u64) -> String {
    fn rate(bps: u64) -> String {
        if bps >= 1_000_000 {
            format!("{:.1} MB/s", bps as f64 / 1e6)
        } else {
            format!("{} kB/s", bps / 1000)
        }
    }
    if recv_bps < 10_000 && sent_bps < 10_000 {
        return String::new();
    }
    format!("{} in, {} out", rate(recv_bps), rate(sent_bps))
}

/// Retrieve and clear the last error from the Go FFI layer.
fn get_last_error() -> String {
    unsafe {
        let ptr = bindings::KD_GetLastErrorAndClear();
        if ptr.is_null() {
            "Unknown error".to_string()
        } else {
            let raw = CStr::from_ptr(ptr).to_string_lossy().to_string();
            humanize_error(&raw)
        }
    }
}

/// One setting as this run has it, empty when the engine knows none: the config
/// file, and the environment over it. The engine alone reads the environment for
/// a setting, so NO_FUSE=0 means the same here as in kd.
unsafe fn config_value(key: &str) -> String {
    let ptr = bindings::KD_GetConfig();
    if ptr.is_null() {
        return String::new();
    }
    value_in(&CStr::from_ptr(ptr).to_string_lossy(), key)
}

/// The value of key in the engine's "key=value" lines.
fn value_in(lines: &str, key: &str) -> String {
    lines
        .lines()
        .filter_map(|line| line.split_once('='))
        .find(|(k, _)| k.trim() == key)
        .map(|(_, v)| v.trim().to_string())
        .unwrap_or_default()
}

// The persisted connect-at-startup target: a contact name or a full
// fingerprint, empty when off.
unsafe fn config_auto_connect_peer() -> String {
    config_value("auto_connect_peer")
}

// Where the friend's files show: the engine's share_path (the share folder in
// the mount). The app opens and shows it as given and never builds it itself.
unsafe fn config_share_path() -> String {
    config_value("share_path")
}

/// Puts the config's values on the Settings card: at start, after a refused
/// value (the field shows the saved value again) and after Reset.
unsafe fn load_settings(app: &MainWindow) {
    let ptr = bindings::KD_GetConfig();
    if ptr.is_null() {
        return;
    }
    let blob = CStr::from_ptr(ptr).to_string_lossy().to_string();
    for line in blob.lines() {
        let Some((key, val)) = line.split_once('=') else {
            continue;
        };
        let val = val.trim();
        let on = val == "true";
        let text = slint::SharedString::from(val);
        match key.trim() {
            "relay" => app.set_cfg_relay(text),
            "save_path" => app.set_cfg_save_path(text),
            "mount_path" => app.set_cfg_mount_path(text),
            "log_file" => app.set_cfg_log_file(text),
            "share_read_only" => app.set_cfg_share_read_only(on),
            "mount_read_only" => app.set_cfg_mount_read_only(on),
            "preserve_metadata" => app.set_cfg_preserve_metadata(on),
            "strict_mode" => app.set_cfg_strict_mode(on),
            "update_check" => app.set_cfg_update_check(on),
            "prefetch_on_open" => app.set_cfg_prefetch_on_open(on),
            "live_collab" => app.set_cfg_live_collab(on),
            "scan_shared_on_start" => app.set_cfg_scan_shared_on_start(on),
            "read_ahead_window_mb" => app.set_cfg_read_ahead_window_mb(text),
            "prefetch_auto_mb" => app.set_cfg_prefetch_auto_mb(text),
            "rescan_shared_seconds" => app.set_cfg_rescan_shared_seconds(text),
            _ => {}
        }
    }
}

/// Friends the person said No thanks to saving, one code per line beside
/// config.toml, so the first-connect offer is not repeated.
unsafe fn contact_offer_declined_path() -> Option<std::path::PathBuf> {
    let ptr = bindings::KD_GetConfigPath();
    if ptr.is_null() {
        return None;
    }
    let cfg = CStr::from_ptr(ptr).to_string_lossy().to_string();
    std::path::Path::new(&cfg)
        .parent()
        .map(|d| d.join("contact-offer-declined"))
}

unsafe fn peer_fingerprint() -> String {
    let ptr = bindings::KD_GetPeerFingerprint();
    if ptr.is_null() {
        return String::new();
    }
    CStr::from_ptr(ptr).to_string_lossy().to_string()
}

unsafe fn contact_offer_declined(fp: &str) -> bool {
    !fp.is_empty()
        && contact_offer_declined_path()
            .and_then(|p| std::fs::read_to_string(p).ok())
            .map_or(false, |s| s.lines().any(|l| l.trim() == fp))
}

unsafe fn decline_contact_offer() {
    let fp = peer_fingerprint();
    if fp.is_empty() || contact_offer_declined(&fp) {
        return;
    }
    if let Some(path) = contact_offer_declined_path() {
        use std::io::Write;
        if let Ok(mut f) = std::fs::OpenOptions::new()
            .create(true)
            .append(true)
            .open(&path)
        {
            let _ = writeln!(f, "{}", fp);
        }
    }
}

unsafe fn load_contacts_model() -> std::rc::Rc<slint::VecModel<ContactInfo>> {
    let auto_peer = config_auto_connect_peer();
    let count = bindings::KD_GetContactCount();
    let mut contacts = Vec::new();
    for i in 0..count {
        let name_ptr = bindings::KD_GetContactName(i);
        let fp_ptr = bindings::KD_GetContactFingerprint(i);
        let name = if name_ptr.is_null() {
            String::new()
        } else {
            CStr::from_ptr(name_ptr).to_string_lossy().to_string()
        };
        let fp = if fp_ptr.is_null() {
            String::new()
        } else {
            CStr::from_ptr(fp_ptr).to_string_lossy().to_string()
        };
        if !name.is_empty() {
            // Match the FULL fingerprint or the name, like ResolveContact.
            let auto =
                !auto_peer.is_empty() && (auto_peer == fp || auto_peer.eq_ignore_ascii_case(&name));
            let truncated_fp = if fp.len() > 16 {
                format!("{}...", &fp[..16])
            } else {
                fp.clone()
            };
            contacts.push(ContactInfo {
                name: slint::SharedString::from(name),
                fingerprint: slint::SharedString::from(truncated_fp),
                online: false,
                auto_connect: auto,
            });
        }
    }
    std::rc::Rc::new(slint::VecModel::from(contacts))
}

// refresh_tokens_status pulls wallet balance + bridge visibility from Go and
// renders the one-line settings summary.
fn refresh_tokens_status(app: &MainWindow) {
    unsafe {
        let ptr = bindings::KD_TokensStatus();
        if ptr.is_null() {
            return;
        }
        let s = CStr::from_ptr(ptr).to_string_lossy().to_string();
        let mut gb = String::new();
        let mut via = String::new();
        let mut paid = false;
        let mut busy = false;
        for line in s.lines() {
            if let Some((k, v)) = line.split_once('=') {
                match k {
                    "wallet_gb" => gb = v.to_string(),
                    "via" => via = v.to_string(),
                    "paid" => paid = v == "true",
                    "busy" => busy = v == "true",
                    _ => {}
                }
            }
        }
        let mut text = if gb.is_empty() || gb == "0.0" {
            "No credit yet. Direct and local transfers are always free.".to_string()
        } else {
            format!("{} GiB left", gb)
        };
        if !via.is_empty() {
            text.push_str(&format!(
                "  ·  via {} ({})",
                via,
                if paid { "priority" } else { "free tier" }
            ));
        }
        if busy {
            text.push_str("  ·  relay busy");
        }
        app.set_tokens_status_text(slint::SharedString::from(text));
        let funded = !(gb.is_empty() || gb == "0.0");
        app.set_tokens_funded(funded);
        app.set_tokens_credit_short(slint::SharedString::from(if funded {
            format!("Relay credit: {} GiB", gb)
        } else {
            String::new()
        }));
    }
}

/// A system notification that only informs (notify.rs; the ones with
/// buttons are notify::ask). Off the UI thread, a failure is silent: the
/// notifier is a courtesy, never a dependency.
fn system_notify(body: &str) {
    notify::plain(body);
}

/// True at most once per `every` for the reminder called `name`, paced by a
/// stamp file in the config directory so the pace survives restarts. With no
/// config directory every call is due.
fn reminder_due(
    cfg_dir: &Option<std::path::PathBuf>,
    name: &str,
    every: std::time::Duration,
) -> bool {
    let Some(dir) = cfg_dir else { return true };
    let stamp = dir.join(format!(".reminder_{}", name));
    if let Ok(modified) = std::fs::metadata(&stamp).and_then(|m| m.modified()) {
        if modified.elapsed().map(|age| age < every).unwrap_or(false) {
            return false;
        }
    }
    let _ = std::fs::write(&stamp, "");
    true
}

/// The engine's state and its one line about the link, as the state timer shows
/// them.
fn engine_state() -> (String, String) {
    unsafe {
        let p = bindings::KD_SessionStateLine();
        if p.is_null() {
            return Default::default();
        }
        let line = CStr::from_ptr(p).to_string_lossy().to_string();
        libc::free(p as *mut libc::c_void);
        let mut parts = line.split('\t').map(str::to_string);
        (
            parts.next().unwrap_or_default(),
            parts.next().unwrap_or_default(),
        )
    }
}

/// What KD_InviteJoin learned about the other side (common.InviteOffer).
#[derive(Deserialize, Default, Clone)]
struct InviteOffer {
    #[serde(default)]
    fingerprint: String,
    #[serde(default)]
    name: String,
    #[serde(default)]
    safety_words: String,
    /// The trust the invite asks for; the engine saves a friend either way.
    #[serde(default)]
    trust: String,
    #[serde(default)]
    full_code: bool,
}

/// The line under the code field for an invite: who it is, once, their safety
/// words, and, when the invite asks to be one of the person's own devices, that
/// it is saved as a friend. The desktop has no switch for that choice yet.
fn invite_hint(offer: &InviteOffer) -> String {
    let mut hint = if offer.name.is_empty() {
        format!(
            "Found a friend with the safety words {}.",
            offer.safety_words
        )
    } else {
        format!(
            "Found {}. Safety words: {}.",
            offer.name, offer.safety_words
        )
    };
    if offer.trust == "mine" {
        hint.push_str(" Asks to be your own device, saved as a friend.");
    }
    hint
}

/// A request waiting for an answer (common.Request), the fields shown.
#[derive(Deserialize, Default)]
struct Request {
    #[serde(default)]
    fingerprint: String,
    #[serde(default)]
    name: String,
    #[serde(default)]
    source: String,
    #[serde(default)]
    safety_words: String,
    #[serde(default)]
    own_safety_words: String,
    #[serde(default)]
    files: Option<KnockFiles>,
}

/// The files a send request announces (common.KnockFiles).
#[derive(Deserialize, Default)]
struct KnockFiles {
    #[serde(default)]
    count: u64,
    #[serde(default)]
    bytes: u64,
}

/// A transfer offer in band (common.TransferOffer), the fields shown.
#[derive(Deserialize, Default)]
struct TransferOffer {
    #[serde(default)]
    id: String,
    #[serde(default)]
    from: String,
    #[serde(default)]
    from_name: String,
    #[serde(default)]
    count: u64,
    #[serde(default)]
    bytes: u64,
    #[serde(default)]
    accepted: bool,
    #[serde(default)]
    done: bool,
}

/// The offer waiting or in progress, if any.
fn offer_now() -> Option<TransferOffer> {
    unsafe { c_json(bindings::KD_Offer()) }
}

/// Reads and frees a JSON answer from the engine. None for NULL (the last
/// error says why) and for a shape the struct does not accept.
unsafe fn c_json<T: serde::de::DeserializeOwned>(p: *mut std::os::raw::c_char) -> Option<T> {
    if p.is_null() {
        return None;
    }
    let text = CStr::from_ptr(p).to_string_lossy().to_string();
    libc::free(p as *mut libc::c_void);
    serde_json::from_str(&text).ok()
}

/// The requests waiting for an answer, oldest first.
fn requests() -> Vec<Request> {
    unsafe { c_json(bindings::KD_Requests()).unwrap_or_default() }
}

/// The four safety words of a code, "" for what is not a code.
fn safety_words(fp: &str) -> String {
    let Ok(c) = CString::new(fp) else {
        return String::new();
    };
    unsafe {
        let p = bindings::KD_SafetyWords(c.as_ptr() as *mut i8);
        if p.is_null() {
            return String::new();
        }
        let words = CStr::from_ptr(p).to_string_lossy().to_string();
        libc::free(p as *mut libc::c_void);
        words
    }
}

/// The notification body of a connect request: both word sets, for the
/// cross-check the person makes before accepting.
fn connect_request_body(their: &str, yours: &str) -> String {
    format!(
        "Their words: {their}. Your words: {yours}. Accept only if their screen shows your words."
    )
}

/// The four safety words of this device's own code: what the friend's screen
/// must show before a request is accepted.
fn own_safety_words() -> String {
    let fp = unsafe {
        let p = bindings::KD_Fingerprint();
        if p.is_null() {
            return String::new();
        }
        let fp = CStr::from_ptr(p).to_string_lossy().to_string();
        libc::free(p as *mut libc::c_void);
        fp
    };
    safety_words(&fp)
}

/// The name to show for the device behind fp: what it said about itself in
/// its request, the offer's name, else its safety words. A label, never an
/// identity: the safety words are the check.
fn request_name(fp: &str) -> String {
    if let Some(r) = requests().into_iter().find(|r| r.fingerprint == fp) {
        if !r.name.is_empty() {
            return r.name;
        }
    }
    if let Some(o) = offer_now() {
        if o.from == fp && !o.from_name.is_empty() {
            return o.from_name;
        }
    }
    let words = safety_words(fp);
    if words.is_empty() {
        "A friend".to_string()
    } else {
        words
    }
}

/// What waits for an answer, as the request card shows it: the requests
/// oldest first, then the offer that waits. An invite this device opened is
/// answered on the join screen, not here.
fn waiting_now() -> Vec<Waiting> {
    const FILES_BODY: &str = "Accept to save them in your inbox folder.";
    let mut out = Vec::new();
    for r in requests() {
        if r.fingerprint.is_empty() || r.source == "invite-join" {
            continue;
        }
        let who = if !r.name.is_empty() {
            r.name.clone()
        } else if !r.safety_words.is_empty() {
            r.safety_words.clone()
        } else {
            "A friend".to_string()
        };
        let (title, body) = match &r.files {
            Some(f) => (
                format!("{who} wants to send {}", files_label(f.count, f.bytes)),
                FILES_BODY.to_string(),
            ),
            None => {
                let own = if r.own_safety_words.is_empty() {
                    own_safety_words()
                } else {
                    r.own_safety_words.clone()
                };
                (
                    format!("{who} wants to connect"),
                    connect_request_body(&r.safety_words, &own),
                )
            }
        };
        out.push(Waiting {
            what: Answer::Request(r.fingerprint),
            title,
            body,
        });
    }
    if let Some(o) = offer_now().filter(|o| !o.accepted && !o.done && !o.id.is_empty()) {
        let who = if o.from_name.is_empty() {
            request_name(&o.from)
        } else {
            o.from_name.clone()
        };
        out.push(Waiting {
            what: Answer::Offer(o.id),
            title: format!("{who} is sending {}", files_label(o.count, o.bytes)),
            body: FILES_BODY.to_string(),
        });
    }
    out
}

/// Shows on the request card what waits now.
fn refresh_request_card(app: &MainWindow, queue: &std::cell::RefCell<Queue>) {
    let card = queue.borrow_mut().update(waiting_now());
    show_request(app, card.as_ref());
}

/// "3 files (2.1 GB)", "1 file"; no size when none is known.
fn files_label(count: u64, bytes: u64) -> String {
    let files = if count == 1 {
        "1 file".to_string()
    } else {
        format!("{count} files")
    };
    if bytes == 0 {
        return files;
    }
    let size = if bytes >= 1_000_000_000 {
        format!("{:.1} GB", bytes as f64 / 1e9)
    } else if bytes >= 1_000_000 {
        format!("{:.1} MB", bytes as f64 / 1e6)
    } else {
        format!("{} kB", bytes / 1000)
    };
    format!("{files} ({size})")
}

/// Answers what `what` names and nothing else: a request (a knock, an invite
/// answer, a LAN tap) or an in-band offer. The notification buttons, the tray
/// and the in-app card all end here.
fn answer(weak: &slint::Weak<MainWindow>, what: Answer, accept: bool) {
    let weak = weak.clone();
    if let (Answer::Request(fp), true) = (&what, accept) {
        // This friend is the one to connect with, not the one of a code that was
        // read before.
        let fp = fp.clone();
        let _ = weak.upgrade_in_event_loop(move |app| {
            if app.get_join_fp() != fp.as_str() {
                drop_join(&app);
            }
        });
    }
    std::thread::spawn(move || {
        let Ok(key) = CString::new(what.parts().1) else {
            return;
        };
        let res = unsafe {
            match what {
                Answer::Request(_) => {
                    bindings::KD_AnswerRequest(key.as_ptr() as *mut i8, accept as i32)
                }
                Answer::Offer(_) => {
                    bindings::KD_AnswerOffer(key.as_ptr() as *mut i8, accept as i32)
                }
            }
        };
        let words = match res {
            0 if !accept => "Declined.".to_string(),
            0 if matches!(what, Answer::Request(_)) => "Accepted. Connecting...".to_string(),
            0 => "Accepted. The files go to your inbox folder.".to_string(),
            1 => NOT_WAITING.to_string(),
            _ => get_last_error(),
        };
        show_toast(&weak, &words);
        if res == -1 {
            // Refused, such as during a session with another friend: the
            // card stays and says why.
            let (kind, key) = what.parts();
            let (kind, key) = (kind.to_string(), key.to_string());
            let _ = weak.upgrade_in_event_loop(move |app| {
                if app.get_request_kind() == kind.as_str() && app.get_request_key() == key.as_str()
                {
                    app.set_request_note(words.into());
                    app.set_request_busy(false);
                }
            });
        }
    });
}

/// What the peer code field did when asked.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Resolved {
    /// A direct address took at once.
    Taken,
    /// The field is empty, the address was refused, or a check already runs.
    Refused,
    /// The engine reads the code off the UI thread; the answer lands later.
    Checking,
}

// Whether a KD_InviteJoin is in flight: Add and Connect wait for it.
static CHECKING_CODE: AtomicBool = AtomicBool::new(false);

thread_local! {
    // The connect the engine runs for the connect screen (auto connect, a redial,
    // an answered invite). The UI thread's own; the state timer looks after it.
    static DIAL: std::cell::Cell<Dial> = const { std::cell::Cell::new(Dial::Idle) };
}

// Whether the app is in Local mode, so a connect error names the next step
// for the mode the person is in (humanize_error).
static LOCAL_MODE: AtomicBool = AtomicBool::new(false);

/// Hands the peer code field to the engine, off the UI thread. An invite link
/// or typed code shows its name and safety words, with its fingerprint in
/// join_fp; `then_connect` presses Connect once the code took.
fn resolve_peer_code(weak: &slint::Weak<MainWindow>, then_connect: bool) -> Resolved {
    let Some(app) = weak.upgrade() else {
        return Resolved::Refused;
    };
    let text = app.get_peer_code().trim().to_string();
    if text.is_empty() {
        return Resolved::Refused;
    }
    if app.get_local_mode() {
        let taken = CString::new(text.as_str())
            .map(|c| unsafe { bindings::KD_SetPeerDirectAddress(c.as_ptr() as *mut i8) } == 0)
            .unwrap_or(false);
        app.set_peer_code_added(taken);
        app.set_peer_code_error(!taken);
        app.set_peer_code_hint(slint::SharedString::default());
        // Local mode has no Connect button, so Add or Enter on an address dials
        // it, as a picked nearby device does. Pairing then works when discovery
        // is blocked.
        if taken && !then_connect {
            app.invoke_join_room_pressed();
        }
        return if taken {
            Resolved::Taken
        } else {
            Resolved::Refused
        };
    }
    if CHECKING_CODE.swap(true, Ordering::SeqCst) {
        return Resolved::Refused;
    }
    app.set_peer_code_error(false);
    app.set_error_message(slint::SharedString::default());
    app.set_status_message(slint::SharedString::default());
    app.set_peer_code_hint("Checking the code...".into());
    let from_link = app.get_join_from_link();
    let weak = weak.clone();
    std::thread::spawn(move || {
        let result = match CString::new(text) {
            Ok(c) => {
                let p = unsafe { bindings::KD_InviteJoin(c.as_ptr() as *mut i8) };
                if p.is_null() {
                    Err(get_last_error())
                } else {
                    unsafe { c_json::<InviteOffer>(p) }.ok_or_else(|| {
                        "The engine's answer could not be read. Try again.".to_string()
                    })
                }
            }
            Err(_) => Err(
                "This is not a KeibiDrop code. Paste the code or the link your friend sent you."
                    .to_string(),
            ),
        };
        CHECKING_CODE.store(false, Ordering::SeqCst);
        let _ = weak.upgrade_in_event_loop(move |app| match result {
            Ok(offer) => {
                app.set_peer_code_error(false);
                app.set_peer_code_added(true);
                let hint = if offer.full_code {
                    app.set_join_fp(slint::SharedString::default());
                    if offer.safety_words.is_empty() {
                        String::new()
                    } else {
                        format!("Friend's code added. Safety words: {}.", offer.safety_words)
                    }
                } else {
                    app.set_join_fp(offer.fingerprint.as_str().into());
                    invite_hint(&offer)
                };
                app.set_peer_code_hint(hint.into());
                if from_link {
                    app.set_status_message(
                        "Opened from a link. Press Connect when you are ready.".into(),
                    );
                }
                if then_connect {
                    app.invoke_connect_pressed();
                }
            }
            Err(why) => {
                app.set_peer_code_added(false);
                app.set_peer_code_error(true);
                app.set_join_fp(slint::SharedString::default());
                app.set_peer_code_hint(why.as_str().into());
                app.set_error_message(why.into());
            }
        });
    });
    Resolved::Checking
}

/// The joiner's Connect for an invite: the engine posts the answer, saves the
/// inviter with the proposed trust and connects in the background. A failure
/// arrives as connect_status.
fn accept_invite(app: &MainWindow, fp: &str) {
    let Ok(c_fp) = CString::new(fp) else {
        return;
    };
    // From this press on the screen connects: the button is Cancel.
    DIAL.set(Dial::Answering);
    app.set_room_action(1);
    app.set_connect_status(slint::SharedString::default());
    app.set_error_message(slint::SharedString::default());
    app.set_status_message(slint::SharedString::default());
    let name = app.get_your_name().to_string();
    let weak = app.as_weak();
    std::thread::spawn(move || {
        save_own_name(&name);
        if unsafe { bindings::KD_AcceptRequest(c_fp.as_ptr() as *mut i8) } != 0 {
            let why = get_last_error();
            let _ = weak.upgrade_in_event_loop(move |app| connect_ended(&app, &why));
        }
    });
}

/// The connect the engine ran for the screen ended without a session: the screen
/// is free again and says why. An invite whose answer went out is used up, so
/// Connect stays for its friend; one that was never answered is read again.
fn connect_ended(app: &MainWindow, why: &str) {
    let unanswered = DIAL.replace(Dial::Idle) == Dial::Answering;
    app.set_room_action(0);
    app.set_connect_status(slint::SharedString::default());
    app.set_status_message(slint::SharedString::default());
    app.set_error_message(why.into());
    let join_fp = app.get_join_fp();
    if requests()
        .iter()
        .any(|r| r.source == "invite-join" && r.fingerprint == join_fp.as_str())
    {
        return; // the invite on the join card still waits: another connect failed
    }
    app.set_join_fp(slint::SharedString::default());
    if unanswered {
        app.set_peer_code_added(false);
        app.set_peer_code_error(true);
        app.set_peer_code_hint(why.into());
    }
}

/// Shows the window and brings it to the front: the tray's Open, a link, a
/// second start, a tap on a notification.
fn show_window(app: &MainWindow) {
    let _ = app.show();
    app.window().with_winit_window(|w| {
        w.set_visible(true);
        w.focus_window();
    });
}

/// A link that reached the app from the OS handler or a second instance. With a
/// session up or a connect in flight it waits until the person disconnects. A
/// link never connects by itself.
fn open_link(app: &MainWindow, url: &str) {
    if urlopen::parse_join_link(url).is_none() {
        println!("Ignored a link that is not an invite link.");
        return;
    }
    show_window(app);
    if app.get_current_screen() != 0 || app.get_room_action() != 0 {
        app.set_join_pending_link(url.into());
        show_toast(
            &app.as_weak(),
            "A link was opened. Disconnect first to use it.",
        );
        return;
    }
    apply_link(app, url);
}

/// Prefills the join screen from the link and reads the card.
fn apply_link(app: &MainWindow, url: &str) {
    app.set_join_pending_link(slint::SharedString::default());
    app.set_peer_code(url.into());
    app.set_peer_code_added(false);
    app.set_peer_code_error(false);
    app.set_join_fp(slint::SharedString::default());
    app.set_peer_code_hint(slint::SharedString::default());
    app.set_join_from_link(true);
    resolve_peer_code(&app.as_weak(), false);
}

/// The first screen after a session, whoever ended it. A friend saved in the
/// session is in the list at once: when the friend left first, it came with the
/// next presence look, up to ten seconds later (2026-12-30).
unsafe fn session_over(app: &MainWindow) {
    let ptr = bindings::KD_Fingerprint();
    if !ptr.is_null() {
        let fp = CStr::from_ptr(ptr).to_string_lossy().to_string();
        app.set_my_code(fp.into());
    }
    app.set_room_action(0);
    app.set_peer_is_persistent(false);
    if !app.get_incognito_mode() {
        app.set_contacts(slint::ModelRc::from(load_contacts_model()));
    }
    // A link that arrived during the session.
    let link = app.get_join_pending_link().to_string();
    if !link.is_empty() {
        apply_link(app, &link);
    }
}

/// Forgets a code the person did not connect to: a pending invite is
/// declined in the engine, a field filled from a link is cleared.
fn drop_join(app: &MainWindow) {
    let fp = app.get_join_fp().to_string();
    if !fp.is_empty() {
        if let Ok(c) = CString::new(fp) {
            unsafe { bindings::KD_DeclineRequest(c.as_ptr() as *mut i8) };
        }
    }
    app.set_join_fp(slint::SharedString::default());
    app.set_peer_code_hint(slint::SharedString::default());
    if app.get_join_from_link() {
        app.set_join_from_link(false);
        app.set_peer_code(slint::SharedString::default());
        app.set_peer_code_added(false);
        app.set_peer_code_error(false);
    }
}

/// A message from the OS handler or a second instance: "show", or
/// "open <link>".
fn handle_message(app: &MainWindow, message: &str) {
    if message.trim() == "quit" {
        app.invoke_quit_app();
        return;
    }
    match message.split_once(' ') {
        Some(("open", url)) => open_link(app, url.trim()),
        Some(("send", path)) => queue_send(app, path),
        _ => show_window(app),
    }
}

// ---- Send with KeibiDrop ------------------------------------------------

use keibidrop_rust::sendqueue::{display_name, SendCollector};

// The paths that arrived and wait for the one-second window, and the paths
// the open dialog holds (the dialog shows names, the engine gets paths).
static SEND_QUEUE: Mutex<Option<SendCollector>> = Mutex::new(None);
static SEND_PATHS: Mutex<Vec<String>> = Mutex::new(Vec::new());

fn absolute_path(p: &str) -> String {
    let path = Path::new(p);
    if path.is_absolute() {
        return p.to_string();
    }
    env::current_dir()
        .map(|d| d.join(path).to_string_lossy().to_string())
        .unwrap_or_else(|_| p.to_string())
}

/// A path from `--send`, a second instance or the Finder service: queued;
/// the window shows at once, the dialog opens when the batch is complete.
fn queue_send(app: &MainWindow, path: &str) {
    if path.trim().is_empty() {
        return;
    }
    let mut q = SEND_QUEUE.lock().unwrap();
    q.get_or_insert_with(SendCollector::default)
        .push(path, std::time::Instant::now());
    show_window(app);
}

/// The collector's batch is due: the dialog opens with every queued name,
/// or grows when it is already open.
fn open_send_dialog(app: &MainWindow, paths: Vec<String>) {
    let mut held = SEND_PATHS.lock().unwrap();
    if !app.get_send_visible() {
        held.clear();
    }
    for p in paths {
        if !held.iter().any(|h| *h == p) {
            held.push(p);
        }
    }
    let names: Vec<slint::SharedString> = held
        .iter()
        .map(|p| slint::SharedString::from(display_name(p)))
        .collect();
    app.set_send_names(slint::ModelRc::new(slint::VecModel::from(names)));
    if !app.get_send_visible() {
        app.set_send_selected(-1);
    }
    app.set_send_visible(true);
    show_window(app);
}

/// Send pressed: the paths go to the engine as one offer to the picked
/// friend, off the UI thread (the engine connects to them first).
fn send_to_friend(weak: &slint::Weak<MainWindow>, contact: &str) {
    let paths: Vec<String> = SEND_PATHS.lock().unwrap().drain(..).collect();
    if paths.is_empty() || contact.is_empty() {
        return;
    }
    let count = paths.len();
    let contact = contact.to_string();
    let weak = weak.clone();
    std::thread::spawn(move || {
        let json = serde_json::to_string(&paths).unwrap_or_else(|_| "[]".to_string());
        let (Ok(c), Ok(j), Ok(note)) = (
            CString::new(contact.clone()),
            CString::new(json),
            CString::new(""),
        ) else {
            return;
        };
        let rc = unsafe {
            bindings::KD_Send(
                c.as_ptr() as *mut i8,
                j.as_ptr() as *mut i8,
                note.as_ptr() as *mut i8,
            )
        };
        let msg = if rc == 0 {
            if count == 1 {
                format!("Sending 1 file to {contact}.")
            } else {
                format!("Sending {count} files to {contact}.")
            }
        } else {
            humanize_error(&get_last_error_raw())
        };
        let _ = slint::invoke_from_event_loop(move || {
            if let Some(app) = weak.upgrade() {
                show_toast(&app.as_weak(), &msg);
            }
        });
    });
}

// ---- the update chip -----------------------------------------------------

#[derive(Deserialize, Default)]
struct UpdateInfo {
    #[serde(default)]
    current: String,
    #[serde(default)]
    latest: String,
    #[serde(default)]
    newer: bool,
    #[serde(default)]
    download_url: String,
    #[serde(default)]
    hint: String,
    #[serde(default)]
    page: String,
}

// What the chip's click opens: the download for this platform, else the
// release page beside the one-line hint.
static UPDATE_LINKS: Mutex<(String, String)> = Mutex::new((String::new(), String::new()));

fn open_url(url: &str) {
    if url.is_empty() {
        return;
    }
    #[cfg(target_os = "macos")]
    let _ = Command::new("open").arg(url).spawn();
    #[cfg(target_os = "linux")]
    let _ = Command::new("xdg-open").arg(url).spawn();
    #[cfg(target_os = "windows")]
    let _ = Command::new("explorer").arg(url).spawn();
}

/// Asks the engine for the newest version off the UI thread: at start and
/// every 24 h from the day's cache, now when the person pressed Check now.
fn check_update(weak: &slint::Weak<MainWindow>, force: bool) {
    let weak = weak.clone();
    std::thread::spawn(move || {
        let info: Option<UpdateInfo> =
            unsafe { c_json(bindings::KD_CheckUpdateJSON(if force { 1 } else { 0 })) };
        let _ = slint::invoke_from_event_loop(move || {
            let Some(app) = weak.upgrade() else { return };
            match info {
                Some(info) if info.newer => {
                    println!("Update available: {}", info.latest);
                    *UPDATE_LINKS.lock().unwrap() = (info.download_url.clone(), info.page.clone());
                    app.set_update_hint(slint::SharedString::from(info.hint.as_str()));
                    app.set_update_available(slint::SharedString::from(info.latest.as_str()));
                }
                Some(info) if force => {
                    let v = if info.current.is_empty() {
                        String::new()
                    } else {
                        format!(" ({})", info.current)
                    };
                    show_toast(&app.as_weak(), &format!("You have the newest version{v}."));
                }
                None if force => show_toast(
                    &app.as_weak(),
                    "Could not reach keibidrop.com. Try again later.",
                ),
                _ => {}
            }
        });
    });
}

// The newest toast. A toast's timer clears only its own text, never a newer
// toast that replaced it.
static TOAST_GEN: AtomicU64 = AtomicU64::new(0);

// What the toast says after a click copied its text.
const TOAST_COPIED: &str = "Copied to clipboard";

/// Whether the app waits for a nearby device to tap it (KD_ListenLAN): Local
/// mode, engine idle, no connect in progress, and the connect screen with its
/// nearby list showing.
fn should_listen_lan(engine_state: &str, screen: i32, room_action: i32, local_mode: bool) -> bool {
    local_mode && engine_state == "idle" && screen == 0 && room_action == 0
}

/// How long a toast stays: about 2 s for a short line, longer for a long
/// one such as an error, at most 8 s.
fn toast_duration(msg: &str) -> std::time::Duration {
    let chars = msg.chars().count() as u64;
    std::time::Duration::from_millis((1500 + chars * 60).clamp(2000, 8000))
}

/// The text a click on the toast copies: the toast's own text, so a person can
/// paste an error into a report. Nothing for an empty toast or for the copy's
/// own confirmation.
fn toast_copy_text(toast: &str) -> Option<String> {
    let t = toast.trim();
    if t.is_empty() || t == TOAST_COPIED {
        return None;
    }
    Some(t.to_string())
}

fn show_toast(weak: &slint::Weak<MainWindow>, msg: &str) {
    let gen = TOAST_GEN.fetch_add(1, Ordering::SeqCst) + 1;
    let w = weak.clone();
    let m = msg.to_string();
    let _ = slint::invoke_from_event_loop(move || {
        if let Some(app) = w.upgrade() {
            app.set_toast_message(slint::SharedString::from(&m));
        }
    });
    let w2 = weak.clone();
    let stay = toast_duration(msg);
    std::thread::spawn(move || {
        std::thread::sleep(stay);
        let _ = slint::invoke_from_event_loop(move || {
            if TOAST_GEN.load(Ordering::SeqCst) != gen {
                return; // a newer toast keeps its own time
            }
            if let Some(app) = w2.upgrade() {
                app.set_toast_message(slint::SharedString::default());
            }
        });
    });
}

/// Keeps the (+) ring turning while dropped or picked files are added. The
/// ring ends the turn it is in (ui.slint Spinner), so one small file still
/// shows a whole turn. Drops that overlap share one count.
struct AddingFiles {
    weak: slint::Weak<MainWindow>,
    busy: Arc<AtomicUsize>,
}

impl AddingFiles {
    fn start(weak: &slint::Weak<MainWindow>, busy: &Arc<AtomicUsize>) -> Self {
        busy.fetch_add(1, Ordering::SeqCst);
        // A drop arrives on the UI thread: set it in the same frame that ends
        // the hover. upgrade() is None on a worker, which queues it instead.
        match weak.upgrade() {
            Some(app) => app.set_adding_files(true),
            None => {
                let _ = weak.upgrade_in_event_loop(|app| app.set_adding_files(true));
            }
        }
        AddingFiles {
            weak: weak.clone(),
            busy: busy.clone(),
        }
    }
}

impl Drop for AddingFiles {
    fn drop(&mut self) {
        if self.busy.fetch_sub(1, Ordering::SeqCst) == 1 {
            let busy = self.busy.clone();
            let _ = self.weak.upgrade_in_event_loop(move |app| {
                app.set_adding_files(busy.load(Ordering::SeqCst) > 0);
            });
        }
    }
}

/// The window opens sized from its screen, in the design's proportions: 70% of the
/// screen's height, at least her frame and at most Theme.zoom-open times it
/// (1.5 looked too big), and never more than fits, which on
/// a small screen means under her frame. Works in the screen's own scale
/// (macOS, Windows and Linux report it alike).
fn first_size(app: &MainWindow) {
    let Some((system, screen)) = app.window().with_winit_window(|w| {
        (
            w.scale_factor() as f32,
            w.current_monitor().map(|m| m.size()),
        )
    }) else {
        return;
    };
    let theme = app.global::<Theme>();
    let (w, h) = (
        theme.get_frame_width() * system,
        theme.get_frame_height() * system,
    );
    let zoom = match screen {
        Some(screen) => {
            let (sw, sh) = (screen.width as f32, screen.height as f32);
            // Room for the menu bar, the dock or taskbar and the title bar.
            let fits = (sw * 0.85 / w).min(sh * 0.85 / h).max(theme.get_zoom_min());
            (sh * 0.7 / h).clamp(1.0, theme.get_zoom_open()).min(fits)
        }
        None => 1.0,
    };
    app.window().set_size(slint::PhysicalSize::new(
        (w * zoom).round() as u32,
        (h * zoom).round() as u32,
    ));
    refit(app);
}

/// The whole UI scales with the window so the design's frame fills it, down to
/// Theme.zoom-min on a small screen: the window's scale factor becomes the
/// screen's times that zoom, and sizes, text and clicks all follow it.
fn fit_zoom(app: &MainWindow, size: slint::winit_030::winit::dpi::PhysicalSize<u32>) {
    if size.width == 0 || size.height == 0 {
        return; // minimised
    }
    let Some(system) = app.window().with_winit_window(|w| w.scale_factor() as f32) else {
        return;
    };
    let theme = app.global::<Theme>();
    let zoom = (size.width as f32 / (theme.get_frame_width() * system))
        .min(size.height as f32 / (theme.get_frame_height() * system))
        .max(theme.get_zoom_min());
    app.set_zoom(zoom);
    if (app.window().scale_factor() - system * zoom).abs() > 0.001 {
        app.window()
            .dispatch_event(slint::platform::WindowEvent::ScaleFactorChanged {
                scale_factor: system * zoom,
            });
    }
}

/// fit_zoom outside a resize: lay the window out again at the new scale.
fn refit(app: &MainWindow) {
    let Some(size) = app.window().with_winit_window(|w| w.inner_size()) else {
        return;
    };
    fit_zoom(app, size);
    let scale = app.window().scale_factor();
    app.window()
        .dispatch_event(slint::platform::WindowEvent::Resized {
            size: slint::LogicalSize::new(size.width as f32 / scale, size.height as f32 / scale),
        });
}

fn humanize_error(msg: &str) -> String {
    humanize_error_in(msg, LOCAL_MODE.load(Ordering::Relaxed))
}

/// The engine's send_failed event in words: KD_Send returns before the
/// engine has connected and offered, so a failure comes later as an event,
/// for every caller of KD_Send.
fn send_failed_message(why: &str, local: bool) -> String {
    format!("The files were not sent: {}", humanize_error_in(why, local))
}

/// humanize_error for a known mode: in Local mode the friend is on the same
/// network and presses no Connect, so the next step says that instead.
fn humanize_error_in(msg: &str, local: bool) -> String {
    // The engine prefixes the step it was in ("create-room: ..."); the
    // sentence after it is what people read.
    let plain = ["create-room: ", "join-room: ", "connect: ", "accept: "]
        .iter()
        .fold(msg.trim(), |m, p| m.strip_prefix(p).unwrap_or(m));
    let lower = plain.to_lowercase();
    // session.ErrPeerTooOld: "Your friend's KeibiDrop is older than 0.5.0;
    // ask them to update." Everything from "Your friend's" on.
    if let Some(i) = lower.find("older than") {
        let start = lower[..i].rfind("your friend").unwrap_or(0);
        return plain[start..].to_string();
    }
    // The other device went away while pairing: it ended the exchange
    // (session.ErrPeerEndedPairing), or its connection closed or reset during
    // the key exchange (Windows: "forcibly closed by the remote host").
    if lower.contains("ended the pairing")
        || (lower.contains("key exchange")
            && (lower.contains("forcibly closed")
                || lower.contains("connection reset")
                || lower.contains("broken pipe")
                || lower.contains("eof")))
    {
        return "The other device left before the pairing finished. Try again.".into();
    }
    // The other device picked another device (session.ErrPeerBusy): its own
    // sentence, whatever step wraps it.
    if lower.contains("connecting with someone else") {
        return "The other device is connecting with someone else. Try again in a moment.".into();
    }
    // The friend a contact's Connect called is in a session (ErrFriendBusy).
    if lower.contains("connected with someone else") {
        return "Your friend is connected with someone else. Try again later.".into();
    }
    // Windows words a timeout as "did not properly respond after a period of
    // time".
    if lower.contains("timeout")
        || lower.contains("timed out")
        || lower.contains("did not properly respond")
    {
        if local {
            return "Your friend didn't respond in time. Check that KeibiDrop is open on their device, in Local mode.".into();
        }
        return "Your friend didn't respond in time. Check that they pressed Connect.".into();
    }
    if lower.contains("relay at full capacity") || lower.contains("relay at maximum capacity") {
        return "Relay is busy. Try again in a minute, or use Local mode.".into();
    }
    if lower.contains("session not established") {
        return "Not connected yet. Exchange codes and press Connect first.".into();
    }
    if lower.contains("not found") && lower.contains("relay") {
        return "Your friend could not be found. Check the code and try again.".into();
    }
    if lower.contains("not found") {
        return "Your friend could not be found. Check that they are online and try again.".into();
    }
    if lower.contains("fingerprint mismatch") {
        return "Security check failed: your friend's identity doesn't match. Exchange codes again.".into();
    }
    if lower.contains("identical fingerprint") {
        return "You entered your own code. Paste your friend's code, not yours.".into();
    }
    if lower.contains("nil pointer") || lower.contains("nil filesystem") {
        return "Something went wrong internally. Try restarting the app.".into();
    }
    if lower.contains("already running") || lower.contains("already mounted") {
        return "Already connected. Disconnect first before starting a new session.".into();
    }
    if lower.contains("invalid session") {
        return "Session expired. Reconnect to continue.".into();
    }
    // Windows: "the target machine actively refused it".
    if lower.contains("connection refused")
        || lower.contains("actively refused")
        || lower.contains("no route")
    {
        if local {
            return "Can't reach your friend. Check that KeibiDrop is open on their device and that you are on the same network.".into();
        }
        return "Can't reach your friend. Check your internet connection or try Local mode.".into();
    }
    if lower.contains("invalid fingerprint") || lower.contains("invalid length") {
        return "Invalid code format. Check that you copied the full code.".into();
    }
    if lower.contains("context canceled")
        || lower.contains("canceled")
        || lower.contains("cancelled")
    {
        return "Connection cancelled.".into();
    }
    // The screen shows no Cancel for a connect it did not start (the engine's
    // own retry, a press that is still unwinding), so the words name none.
    if lower.contains("already in progress") {
        return "Still finishing the last connection attempt. Try again in a moment.".into();
    }
    // The engine's own sentences (invites, trust, the wizard) end with a
    // period and say what to do next. Anything else gets the next step.
    if plain.ends_with('.') {
        return plain.to_string();
    }
    format!(
        "{}. Try again. If it keeps happening, press Report problem.",
        plain
    )
}

/// Shared logic for Create Room / Join Room buttons.
fn connect_room(
    weak: slint::Weak<MainWindow>,
    running: Arc<AtomicBool>,
    downloads: Arc<Mutex<HashMap<String, DownloadInfo>>>,
    save_path: String,
    current_folder: Arc<Mutex<String>>,
    target_screen: i32,
    create: bool,
) {
    let room_action_val = if create { 1 } else { 2 };

    // Set button state immediately on UI thread
    let weak_pre = weak.clone();
    let _ = slint::invoke_from_event_loop(move || {
        if let Some(app) = weak_pre.upgrade() {
            app.set_room_action(room_action_val);
            app.set_error_message(slint::SharedString::default());
            app.set_status_message(slint::SharedString::from(if create {
                "Creating room..."
            } else {
                "Joining room..."
            }));
        }
    });

    std::thread::spawn(move || unsafe {
        let res = if create {
            bindings::KD_CreateRoom()
        } else {
            bindings::KD_JoinRoom()
        };

        if res != 0 {
            let err = get_last_error();
            eprintln!(
                "Failed to {} room: {}",
                if create { "create" } else { "join" },
                err
            );
            let weak_err = weak.clone();
            let _ = slint::invoke_from_event_loop(move || {
                if let Some(app) = weak_err.upgrade() {
                    app.set_room_action(0);
                    app.set_status_message(slint::SharedString::default());
                    app.set_error_message(slint::SharedString::from(err));
                }
            });
            return;
        }

        println!(
            "Room {} successfully",
            if create { "created" } else { "joined" }
        );
        finish_connect_ui(
            weak,
            running,
            downloads,
            save_path,
            current_folder,
            target_screen,
        );
    });
}

/// Connect using deterministic fingerprint tiebreaker (WAN mode).
fn connect_room_auto(
    weak: slint::Weak<MainWindow>,
    running: Arc<AtomicBool>,
    downloads: Arc<Mutex<HashMap<String, DownloadInfo>>>,
    save_path: String,
    current_folder: Arc<Mutex<String>>,
    target_screen: i32,
    contact: Option<(CString, String)>, // its code and name: the engine calls it first
) {
    println!("Connecting (auto role)...");
    let who = match &contact {
        Some((_, name)) => name.clone(),
        None => "your friend".to_string(),
    };

    let weak_pre = weak.clone();
    let _ = slint::invoke_from_event_loop(move || {
        if let Some(app) = weak_pre.upgrade() {
            app.set_room_action(1);
            app.set_error_message(slint::SharedString::default());
            app.set_status_message(slint::SharedString::from("Connecting..."));
            app.set_connect_status(slint::SharedString::default());
        }
    });

    let countdown_weak = weak.clone();
    let countdown_running = Arc::new(AtomicBool::new(true));
    let countdown_flag = countdown_running.clone();
    std::thread::spawn(move || {
        let total_secs: u64 = 595;
        for elapsed in 0..total_secs {
            if !countdown_flag.load(Ordering::Relaxed) {
                break;
            }
            std::thread::sleep(std::time::Duration::from_secs(1));
            let remaining = total_secs - elapsed;
            let mins = remaining / 60;
            let secs = remaining % 60;
            let msg = format!("Waiting for {who}... ({mins}:{secs:02} remaining)");
            let w = countdown_weak.clone();
            let _ = slint::invoke_from_event_loop(move || {
                if let Some(app) = w.upgrade() {
                    if app.get_room_action() != 0 {
                        app.set_connect_status(slint::SharedString::from(msg));
                    }
                }
            });
        }
    });

    std::thread::spawn(move || unsafe {
        let res = match &contact {
            Some((fp, _)) => bindings::KD_ConnectToContact(fp.as_ptr() as *mut i8),
            None => bindings::KD_Connect(),
        };
        countdown_running.store(false, Ordering::Relaxed);

        if res != 0 {
            let err = get_last_error();
            eprintln!("Connect failed: {}", err);
            let weak_err = weak.clone();
            let _ = slint::invoke_from_event_loop(move || {
                if let Some(app) = weak_err.upgrade() {
                    app.set_room_action(0);
                    app.set_status_message(slint::SharedString::default());
                    app.set_connect_status(slint::SharedString::default());
                    app.set_error_message(slint::SharedString::from(err));
                }
            });
            return;
        }

        println!("Connected successfully");
        finish_connect_ui(
            weak,
            running,
            downloads,
            save_path,
            current_folder,
            target_screen,
        );
    });
}

/// The connected friend, a contact here (KD_PeerInfo).
#[derive(Deserialize, Default)]
struct Friend {
    /// What it calls itself.
    #[serde(default)]
    name: String,
    /// What it is called in the contacts here.
    #[serde(default)]
    label: String,
}

impl Friend {
    /// Who the session is with and where to find them again. The two names can
    /// differ, and a person looked for the one they did not see (2026-12-30).
    fn connected(&self) -> String {
        if self.name.is_empty() || self.name == self.label {
            format!("Connected to {} (in your contacts).", self.label)
        } else {
            format!(
                "Connected to {} ({} in your contacts).",
                self.name, self.label
            )
        }
    }
}

/// The post-connect tail every session gets, whoever started it: wire the
/// engine's events, start the file watcher, land on the connected screen.
/// The connect screen's mirror runs it for a session the engine started on
/// its own (auto-connect), which used to leave the screen where it was.
unsafe fn finish_connect_ui(
    weak: slint::Weak<MainWindow>,
    running: Arc<AtomicBool>,
    downloads: Arc<Mutex<HashMap<String, DownloadInfo>>>,
    save_path: String,
    current_folder: Arc<Mutex<String>>,
    target_screen: i32,
) {
    // Wire health/reconnect events into the Go event channel.
    bindings::KD_SetupEventCallbacks();
    running.store(true, Ordering::Relaxed);
    start_file_watcher(
        running.clone(),
        weak.clone(),
        downloads,
        save_path,
        current_folder,
    );

    let peer_persistent = bindings::KD_IsPeerPersistent() != 0;
    let peer_already_contact = bindings::KD_IsPeerAlreadyContact() != 0;
    // The first time with a friend who is not a contact, offer to save them,
    // unless the person said No thanks to this friend before.
    let offer_contact =
        peer_persistent && !peer_already_contact && !contact_offer_declined(&peer_fingerprint());
    if peer_already_contact {
        let friend: Friend = c_json(bindings::KD_PeerInfo()).unwrap_or_default();
        show_toast(&weak, &friend.connected());
    }
    let _ = slint::invoke_from_event_loop(move || {
        if let Some(app) = weak.upgrade() {
            app.set_room_action(0);
            app.set_status_message(slint::SharedString::default());
            app.set_connect_status(slint::SharedString::default());
            app.set_error_message(slint::SharedString::default());
            app.set_peer_is_persistent(peer_persistent);
            app.set_peer_already_saved(peer_already_contact);
            // Teleport's background is the connect screen it leaves, blurred.
            if target_screen == 2 {
                install_screen_backdrop(&app);
            }
            app.set_current_screen(target_screen);
            if offer_contact && !app.get_incognito_mode() {
                app.set_save_contact_visible(true);
            }
        }
    });
}

// Queue the one-time FUSE offer after a first successful save.
fn maybe_offer_fuse(weak: &slint::Weak<MainWindow>, pending: &Arc<AtomicBool>) {
    if !pending.swap(false, Ordering::SeqCst) {
        return;
    }
    let weak = weak.clone();
    let _ = slint::invoke_from_event_loop(move || {
        if let Some(app) = weak.upgrade() {
            if app.get_current_screen() == 1 && !app.get_fuse_mode() {
                app.set_fuse_offer_visible(true);
            }
        }
    });
}

/// Restarts the process with Slint's software renderer and never returns.
///
/// A Windows RDP session, a virtual machine without a GPU driver, and old
/// integrated cards all answer with the generic OpenGL 1.1 context, which has
/// no shaders, so femtovg cannot start and no window ever opens. The software
/// renderer is compiled in and needs no GPU, but Slint picks a backend once per
/// process, so reaching it takes a fresh one. KD_RENDERER_FALLBACK holds the
/// retry to a single round.
fn restart_with_software_renderer(err: slint::PlatformError) -> ! {
    unsafe {
        bindings::KD_Stop();
    }

    if std::env::var_os("KD_RENDERER_FALLBACK").is_some() {
        eprintln!("KeibiDrop cannot open a window, even with software rendering: {err}");
        std::process::exit(1);
    }

    eprintln!("Hardware rendering is unavailable ({err}). Restarting with software rendering.");

    let exe = match std::env::current_exe() {
        Ok(path) => path,
        Err(e) => {
            eprintln!("KeibiDrop cannot restart itself: {e}");
            std::process::exit(1);
        }
    };

    let code = std::process::Command::new(exe)
        .args(std::env::args_os().skip(1))
        .env("KD_RENDERER_FALLBACK", "1")
        .env("SLINT_BACKEND", "winit-software")
        .status()
        .map(|status| status.code().unwrap_or(1))
        .unwrap_or_else(|e| {
            eprintln!("KeibiDrop cannot restart itself: {e}");
            1
        });
    std::process::exit(code);
}

fn main() {
    // "keibidrop --version" prints and exits; any other argument starts the window.
    if env::args().skip(1).any(|a| a == "--version" || a == "-V") {
        let v = unsafe {
            let p = bindings::KD_GetVersion();
            if p.is_null() {
                "unknown".to_string()
            } else {
                CStr::from_ptr(p).to_string_lossy().to_string()
            }
        };
        println!("keibidrop {}", v);
        return;
    }
    // A login item starts the app with --hidden: the tray icon, no window.
    let hidden_start = env::args().skip(1).any(|a| a == "--hidden");
    // An invite link on the command line: Windows and Linux open a link this
    // way; macOS sends an Apple Event instead (urlopen.rs).
    let link_arg = env::args()
        .skip(1)
        .find(|a| urlopen::parse_join_link(a).is_some());
    // "Send with KeibiDrop": every path after --send. Explorer and the Finder
    // may start one process per item; the collector joins them.
    let send_args: Vec<String> = {
        let args: Vec<String> = env::args().skip(1).collect();
        match args.iter().position(|a| a == "--send") {
            Some(i) => args[i + 1..]
                .iter()
                .filter(|p| !p.starts_with("--") && !p.trim().is_empty())
                .map(|p| absolute_path(p))
                .collect(),
            None => Vec::new(),
        }
    };
    #[cfg(unix)]
    unsafe {
        libc::signal(libc::SIGPIPE, libc::SIG_IGN);
    }

    // None when no clipboard is available (headless, some Wayland setups);
    // the copy button then shows an error toast instead of panicking.
    let mut ctx = ClipboardContext::new().ok();

    let fuse_present = is_fuse_present();
    // First run = no config file and no persisted identity. Use FUSE when
    // the driver is already installed, direct transfer when it is not, and
    // persist the choice. The saved file also pins the default relay.
    let (first_run, cfg_dir) = unsafe {
        let cfg_path = {
            let ptr = bindings::KD_GetConfigPath();
            if ptr.is_null() {
                String::new()
            } else {
                CStr::from_ptr(ptr).to_string_lossy().to_string()
            }
        };
        let config_exists = !cfg_path.is_empty() && std::path::Path::new(&cfg_path).exists();
        let cfg_dir = std::path::Path::new(&cfg_path)
            .parent()
            .map(|d| d.to_path_buf());
        let identity_exists = cfg_dir
            .as_ref()
            .map(|d| d.join("identity.enc").exists())
            .unwrap_or(false);
        (!config_exists && !identity_exists, cfg_dir)
    };
    // One instance per config folder: a second start hands its link, or just
    // "show", to the running one and leaves.
    if let Some(dir) = &cfg_dir {
        let messages: Vec<String> = if !send_args.is_empty() {
            send_args.iter().map(|p| format!("send {p}")).collect()
        } else {
            vec![match &link_arg {
                Some(url) => format!("open {url}"),
                None => "show".to_string(),
            }]
        };
        if urlopen::hand_to_running_all(dir, &messages) {
            println!("KeibiDrop is already running: handed over.");
            return;
        }
        // Several starts at once (Explorer's one process per selected item):
        // one takes the lock and starts, the others wait for its endpoint,
        // hand their paths over and leave.
        if !urlopen::claim_instance(dir) {
            if urlopen::wait_and_hand(dir, &messages, std::time::Duration::from_secs(5)) {
                println!("KeibiDrop is starting elsewhere: handed over.");
                return;
            }
            if !urlopen::reclaim_instance(dir) {
                println!("Another KeibiDrop is starting; this one leaves.");
                return;
            }
        }
    }
    if first_run {
        // What this computer can do, not what NO_FUSE says for this run.
        unsafe {
            bindings::KD_SetNoFUSE(if fuse_present { 0 } else { 1 });
        }
    }
    let no_fuse = unsafe { config_value("no_fuse") } == "true";
    let use_fuse = fuse_present && !no_fuse;
    println!(
        "FUSE present: {}, no_fuse: {}, first run: {}, using FUSE: {}",
        fuse_present, no_fuse, first_run, use_fuse
    );

    // The FUSE offer shows once ever: after the first successful save,
    // never again once the marker file exists.
    let reminder_dir = cfg_dir.clone();
    let fuse_offer_marker = cfg_dir.as_ref().map(|d| d.join(".fuse_offer_done"));
    let fuse_offer_pending = Arc::new(AtomicBool::new(
        fuse_offer_marker
            .as_ref()
            .map(|m| !m.exists())
            .unwrap_or(false),
    ));

    // Local mode: direct LAN connection, skip relay
    let local_mode_env = unsafe { config_value("local") } == "true";
    println!("Local mode: {}", local_mode_env);

    // Collab-sync flags (prefetch_on_open, push_on_write) are owned by the engine
    // config, the single source of truth, so the UI does NOT compute a default
    // here. It passes -1 ("use config") to KD_Initialize; KEIBIDROP_PREFETCH_ON_OPEN
    // and KEIBIDROP_PUSH_ON_WRITE are honored engine-side (config.applyEnvOverrides).
    // This removes the old divergence where the UI forced prefetch_on_open=true
    // whenever FUSE was on, downloading whole files on every Open (the Explorer/
    // Photos freeze on folder scans).

    // Empty or 0 => the engine takes the value from its settings.
    let from_settings = CString::default();

    // Shared download state
    let downloads: Arc<Mutex<HashMap<String, DownloadInfo>>> = Arc::new(Mutex::new(HashMap::new()));

    // Folder navigation state (shared with file watcher and callbacks)
    let current_folder: Arc<Mutex<String>> = Arc::new(Mutex::new(String::new()));

    unsafe {
        let result = bindings::KD_Initialize(
            from_settings.as_ptr() as *mut i8, // relay
            0,                                 // inbound port
            0,                                 // outbound port
            from_settings.as_ptr() as *mut i8, // mount path
            from_settings.as_ptr() as *mut i8, // save path
            if use_fuse { 1 } else { 0 },
            -1, // prefetch_on_open: -1 = use engine config (single source of truth)
            -1, // push_on_write: -1 = use engine config (single source of truth)
        );

        // A failed start used to leave the placeholder code on screen, which reads
        // as "the app is broken" (BUGS 18). Keep the cause for the connect screen.
        let engine_error = if result != 0 {
            let raw = get_last_error_raw();
            eprintln!(
                "Failed to initialize KeibiDrop, error code: {}: {}",
                result, raw
            );
            Some(engine_start_message(&raw))
        } else {
            None
        };

        // Retrieve our fingerprint
        let my_fp = {
            let ptr = bindings::KD_Fingerprint();
            if ptr.is_null() {
                "unknown".to_string()
            } else {
                CStr::from_ptr(ptr).to_string_lossy().to_string()
            }
        };
        println!("Our fingerprint: {}", my_fp);

        // Build UI
        let app = match MainWindow::new() {
            Ok(app) => app,
            Err(e) => restart_with_software_renderer(e),
        };

        // Set window icon from embedded PNG
        app.window().with_winit_window(|winit_win| {
            let icon_bytes = include_bytes!("../assets/icon-256.png");
            if let Ok(img) = image::load_from_memory(icon_bytes) {
                let rgba = img.to_rgba8();
                let (w, h) = rgba.dimensions();
                if let Ok(icon) =
                    slint::winit_030::winit::window::Icon::from_rgba(rgba.into_raw(), w, h)
                {
                    winit_win.set_window_icon(Some(icon));
                }
            }
        });

        // Links and second starts reach the window from any thread.
        {
            let weak = app.as_weak();
            let deliver = move |message: String| {
                let _ = weak.upgrade_in_event_loop(move |app| handle_message(&app, &message));
            };
            if let Some(dir) = &cfg_dir {
                urlopen::serve(dir, deliver.clone());
            }
            #[cfg(target_os = "windows")]
            {
                // An installer's Restart Manager, or a logoff, asks the app to
                // close through its windows: quit cleanly, as the tray's Quit.
                urlopen::win::install_session_end(deliver.clone());
            }
            #[cfg(target_os = "macos")]
            {
                // The Finder service's paths and Cmd+Q take the same route as
                // a link; the Quit item exists once winit built the menu.
                urlopen::mac::install_services(deliver.clone());
                // The menu appears as the app finishes launching: try until the
                // Quit item is rewired, ten seconds at most.
                let quit_deliver = deliver.clone();
                let quit_timer = std::rc::Rc::new(slint::Timer::default());
                let quit_timer_stop = quit_timer.clone();
                let tries = std::rc::Rc::new(std::cell::Cell::new(0));
                quit_timer.start(
                    slint::TimerMode::Repeated,
                    std::time::Duration::from_millis(250),
                    move || {
                        tries.set(tries.get() + 1);
                        if urlopen::mac::hook_quit(quit_deliver.clone()) || tries.get() > 40 {
                            quit_timer_stop.stop();
                        }
                    },
                );
                std::mem::forget(quit_timer);
                urlopen::mac::install(deliver);
            }
            #[cfg(not(target_os = "macos"))]
            drop(deliver);
        }
        // The one-second join of "Send with KeibiDrop" paths: the dialog opens
        // once the batch is complete, with the paths from argv first.
        app.set_windows(cfg!(windows));
        if env::var("KEIBIDROP_SEND_DIALOG")
            .map(|v| v == "0")
            .unwrap_or(false)
        {
            app.set_send_enabled(false);
        }
        // KEIBIDROP_VIEW=old or new starts in that view and shows the chip that
        // switches them. Without it the app has one view.
        if let Ok(view) = env::var("KEIBIDROP_VIEW") {
            app.set_view_switch(true);
            app.set_new_view(view != "old");
        }
        for p in &send_args {
            queue_send(&app, p);
        }
        let send_timer = slint::Timer::default();
        {
            let weak_send = app.as_weak();
            send_timer.start(
                slint::TimerMode::Repeated,
                std::time::Duration::from_millis(200),
                move || {
                    let batch = {
                        let mut q = SEND_QUEUE.lock().unwrap();
                        match q.as_mut() {
                            Some(c) if c.due(std::time::Instant::now()) => Some(c.take()),
                            _ => None,
                        }
                    };
                    if let (Some(paths), Some(app)) = (batch, weak_send.upgrade()) {
                        open_send_dialog(&app, paths);
                    }
                },
            );
        }
        {
            let weak_confirm = app.as_weak();
            app.on_send_confirm(move |contact| {
                if let Some(app) = weak_confirm.upgrade() {
                    app.set_send_visible(false);
                    app.set_send_selected(-1);
                }
                send_to_friend(&weak_confirm, contact.as_str());
            });
            let weak_cancel = app.as_weak();
            app.on_send_cancel(move || {
                SEND_PATHS.lock().unwrap().clear();
                if let Some(app) = weak_cancel.upgrade() {
                    app.set_send_visible(false);
                    app.set_send_selected(-1);
                }
            });
        }
        // Whether a tray icon exists: then the X and the close button hide the
        // window and Quit lives in the tray menu.
        let tray_present = std::rc::Rc::new(std::cell::Cell::new(false));

        app.set_my_code(slint::SharedString::from(my_fp.clone()));
        app.set_mount_path(config_share_path().into()); // what Open Folder opens
        if let Some(msg) = &engine_error {
            app.set_my_code(slint::SharedString::default());
            app.set_engine_error(slint::SharedString::from(msg.as_str()));
        }
        let cfg_dir_quit = cfg_dir.clone();
        app.on_engine_quit(move || {
            if let Some(d) = &cfg_dir_quit {
                urlopen::forget_endpoint(d);
            }
            std::process::exit(0)
        });
        let cfg_dir_retry = cfg_dir.clone();
        app.on_engine_retry(move || {
            if let Some(d) = &cfg_dir_retry {
                urlopen::forget_endpoint(d);
            }
            // A clean restart of this executable is the reliable retry: the engine
            // is not re-entrant after a failed start.
            if let Ok(exe) = env::current_exe() {
                let _ = std::process::Command::new(exe).spawn();
            }
            std::process::exit(0);
        });

        // Version display
        let version_ptr = bindings::KD_GetVersion();
        if !version_ptr.is_null() {
            let version_str = CStr::from_ptr(version_ptr).to_string_lossy().to_string();
            app.set_version_text(slint::SharedString::from(version_str));
        }

        // Settings: relay-credit summary
        refresh_tokens_status(&app);

        // Settings: populate from Go config
        load_settings(&app);

        // Every save-folder operation below uses the engine's own path.
        let to_save = config_value("save_path");

        let cfg_path_ptr = bindings::KD_GetConfigPath();
        if !cfg_path_ptr.is_null() {
            app.set_cfg_config_path(slint::SharedString::from(
                CStr::from_ptr(cfg_path_ptr).to_string_lossy().as_ref(),
            ));
        }

        // FUSE mode toggle
        app.set_fuse_available(fuse_present);
        app.set_fuse_mode(use_fuse);
        if !fuse_present {
            let hint = if cfg!(target_os = "macos") {
                "Install macFUSE: macfuse.github.io"
            } else if cfg!(target_os = "windows") {
                "Install WinFsp: winfsp.dev"
            } else {
                "Install fuse3: sudo apt install fuse3"
            };
            app.set_fuse_install_hint(hint.into());
        }
        app.on_fuse_mode_toggled(move |enabled| {
            println!("FUSE mode toggled: {}", enabled);
            bindings::KD_SetFUSEMode(if enabled { 1 } else { 0 });
            // Persist, so kd/cli and the next launch agree with the toggle.
            bindings::KD_SetNoFUSE(if enabled { 0 } else { 1 });
        });

        // Local mode toggle
        let local_addr = {
            let ptr = bindings::KD_GetLinkLocalAddress();
            if ptr.is_null() {
                String::new()
            } else {
                CStr::from_ptr(ptr).to_string_lossy().to_string()
            }
        };
        println!("Local address to give a friend: {}", local_addr);
        app.set_local_mode(local_mode_env);
        LOCAL_MODE.store(local_mode_env, Ordering::Relaxed);
        app.set_local_address(slint::SharedString::from(&local_addr));
        if local_mode_env {
            bindings::KD_SetLocalMode(1);
            // The same as the toggle: discovery fills the nearby list, and the
            // state poll starts the listen for a device that taps this one.
            bindings::KD_StartDiscovery();
        }
        app.on_local_mode_toggled(move |enabled| {
            println!("Local mode toggled: {}", enabled);
            LOCAL_MODE.store(enabled, Ordering::Relaxed);
            bindings::KD_SetLocalMode(if enabled { 1 } else { 0 });
            if enabled {
                bindings::KD_StartDiscovery();
                let name_ptr = bindings::KD_GetDiscoveryName();
                if !name_ptr.is_null() {
                    let name = CStr::from_ptr(name_ptr).to_string_lossy().to_string();
                    println!("Discovery name: {}", name);
                }
                // No CreateRoom here: the state poll runs KD_ListenLAN while
                // the app is idle. A tap here ends that listen, and the
                // tiebreaker picks who creates.
            } else {
                bindings::KD_StopListenLAN();
                bindings::KD_StopDiscovery();
            }
        });

        // Poll discovered peers when in local mode
        let weak_disc = app.as_weak();
        std::thread::spawn(move || {
            loop {
                std::thread::sleep(std::time::Duration::from_secs(2));
                let weak = weak_disc.clone();
                let _ = slint::invoke_from_event_loop(move || {
                    if let Some(app) = weak.upgrade() {
                        if !app.get_local_mode() {
                            app.set_discovery_name(slint::SharedString::from(""));
                            let empty: Vec<DiscoveredPeer> = vec![];
                            app.set_discovered_peers(slint::ModelRc::new(slint::VecModel::from(
                                empty,
                            )));
                            return;
                        }
                        let name_ptr = bindings::KD_GetDiscoveryName();
                        if !name_ptr.is_null() {
                            let name = CStr::from_ptr(name_ptr).to_string_lossy().to_string();
                            app.set_discovery_name(slint::SharedString::from(name));
                        }
                        let count = bindings::KD_GetDiscoveredPeerCount();
                        let mut peers: Vec<DiscoveredPeer> = Vec::new();
                        for i in 0..count {
                            let n = bindings::KD_GetDiscoveredPeerName(i);
                            let a = bindings::KD_GetDiscoveredPeerAddr(i);
                            if !n.is_null() && !a.is_null() {
                                peers.push(DiscoveredPeer {
                                    name: slint::SharedString::from(
                                        CStr::from_ptr(n).to_string_lossy().as_ref(),
                                    ),
                                    addr: slint::SharedString::from(
                                        CStr::from_ptr(a).to_string_lossy().as_ref(),
                                    ),
                                });
                            }
                        }
                        // Only a changed list replaces the model: Slint drops a
                        // click when its model is replaced between press and
                        // release, and this ran every 2 s under a Connect press.
                        let shown = app.get_discovered_peers();
                        let same = slint::Model::row_count(&shown) == peers.len()
                            && peers.iter().enumerate().all(|(i, p)| {
                                slint::Model::row_data(&shown, i)
                                    .is_some_and(|s| s.name == p.name && s.addr == p.addr)
                            });
                        if !same {
                            app.set_discovered_peers(slint::ModelRc::new(slint::VecModel::from(
                                peers,
                            )));
                        }
                    }
                });
            }
        });

        // Handle discovered peer selection
        let weak_peer_sel = app.as_weak();
        app.on_discovery_peer_selected(move |idx| {
            let addr_ptr = bindings::KD_GetDiscoveredPeerAddr(idx);
            let name_ptr = bindings::KD_GetDiscoveredPeerName(idx);
            let my_name_ptr = bindings::KD_GetDiscoveryName();
            if !addr_ptr.is_null() && !name_ptr.is_null() && !my_name_ptr.is_null() {
                let addr = CStr::from_ptr(addr_ptr).to_string_lossy().to_string();
                let peer_name = CStr::from_ptr(name_ptr).to_string_lossy().to_string();
                let my_name = CStr::from_ptr(my_name_ptr).to_string_lossy().to_string();
                println!("Selected peer: {} ({})", peer_name, addr);

                // One decider in the Go core (same as the CLI + mobile): lower name creates,
                // colliding names break the tie on LAN IPv4 so both sides never pick join.
                let my_name_c = CString::new(my_name.clone()).unwrap();
                let peer_name_c = CString::new(peer_name.clone()).unwrap();
                let addr_c = CString::new(addr.clone()).unwrap();
                let i_am_creator = bindings::KD_DecideLocalRole(
                    my_name_c.as_ptr() as *mut i8,
                    peer_name_c.as_ptr() as *mut i8,
                    addr_c.as_ptr() as *mut i8,
                ) != 0;

                bindings::KD_SetPeerDirectAddress(addr_c.as_ptr() as *mut i8);

                if let Some(app) = weak_peer_sel.upgrade() {
                    app.set_peer_code(slint::SharedString::from(&addr));
                    if i_am_creator {
                        println!(
                            "I'm creator (listener), invoking CreateRoom for {}",
                            peer_name
                        );
                        app.invoke_create_room_pressed();
                    } else {
                        println!("I'm joiner, invoking JoinRoom to {}", peer_name);
                        app.invoke_join_room_pressed();
                    }
                }
            }
        });

        // Add: a full code, an invite link or a typed code (the engine tells
        // them apart), or a direct address in local mode.
        let weak = app.as_weak();
        app.on_add_peer_code(move || {
            resolve_peer_code(&weak, false);
        });

        // Handle Copy: copy fingerprint or local address to clipboard
        let weak_copy = app.as_weak();
        let weak_toast_copy = app.as_weak();
        let local_addr_copy = local_addr.clone();
        app.on_copy_my_code(move || {
            let text = if let Some(app) = weak_copy.upgrade() {
                if app.get_local_mode() {
                    local_addr_copy.clone()
                } else {
                    app.get_my_code().to_string()
                }
            } else {
                my_fp.clone()
            };
            match ctx.as_mut().map(|c| c.set_contents(text)) {
                Some(Ok(())) => show_toast(&weak_toast_copy, TOAST_COPIED),
                _ => show_toast(
                    &weak_toast_copy,
                    "Could not copy. Select the code and copy it manually.",
                ),
            }
        });

        // A click on the toast copies its text (toast_copy_text), so a long
        // error can be pasted into a report. Its own clipboard handle, as the
        // invite link's below.
        let weak_toast_click = app.as_weak();
        let mut toast_ctx = ClipboardContext::new().ok();
        app.on_toast_clicked(move || {
            let Some(app) = weak_toast_click.upgrade() else {
                return;
            };
            let Some(text) = toast_copy_text(&app.get_toast_message()) else {
                return;
            };
            if let Some(Ok(())) = toast_ctx.as_mut().map(|c| c.set_contents(text)) {
                show_toast(&weak_toast_click, TOAST_COPIED);
            }
        });

        // Handle Copy invite link: the same code inside a page that also carries
        // the download and says what to send back. Its own clipboard handle
        // because the one above is owned by that closure.
        let weak_invite = app.as_weak();
        let weak_toast_invite = app.as_weak();
        let mut invite_ctx = ClipboardContext::new().ok();
        app.on_copy_invite_link(move || {
            let code = match weak_invite.upgrade() {
                Some(app) => app.get_my_code().to_string(),
                None => return,
            };
            if code.is_empty() {
                show_toast(
                    &weak_toast_invite,
                    "No code yet. Wait for the app to finish starting.",
                );
                return;
            }
            let link = invite_link(&code);
            if link.is_empty() {
                show_toast(
                    &weak_toast_invite,
                    "Could not build the link. Send your code instead.",
                );
                return;
            }
            match invite_ctx.as_mut().map(|c| c.set_contents(link)) {
                Some(Ok(())) => show_toast(
                    &weak_toast_invite,
                    "Invite link copied. Send it in any chat.",
                ),
                _ => show_toast(
                    &weak_toast_invite,
                    "Could not copy. Send your code instead.",
                ),
            }
        });

        // The invite on the first screen. The engine makes it and waits for the
        // answer; that arrives as invite_answered, then a request card.
        app.set_your_name(own_name().into());
        show_open_invite(&app);
        let weak_name = app.as_weak();
        app.on_your_name_accepted(move || {
            if let Some(app) = weak_name.upgrade() {
                save_own_name(&app.get_your_name());
            }
        });
        let weak_make = app.as_weak();
        app.on_add_make(move |form, own| {
            let Some(app) = weak_make.upgrade() else {
                return;
            };
            app.set_add_busy(true);
            let (name, note) = (
                app.get_your_name().to_string(),
                app.get_add_for().to_string(),
            );
            let (form, trust) = (form.to_string(), if own { "mine" } else { "friend" });
            let weak = weak_make.clone();
            // The relay is asked: off the UI thread.
            std::thread::spawn(move || {
                save_own_name(&name);
                let made = invite_create(&form, trust, &note);
                let _ = weak.upgrade_in_event_loop(move |app| {
                    app.set_add_busy(false);
                    match made {
                        Ok(inv) => {
                            show_open_invite(&app);
                            if inv.form != "code" {
                                app.invoke_add_copy();
                            }
                        }
                        Err(why) => show_toast(&app.as_weak(), &humanize_error(&why)),
                    }
                });
            });
        });
        let weak_for = app.as_weak();
        app.on_add_for_edited(move || {
            if let Some(app) = weak_for.upgrade() {
                let id = app.get_add_id().to_string();
                if !id.is_empty() {
                    invite_note(&id, &app.get_add_for());
                }
            }
        });
        let weak_copy_inv = app.as_weak();
        let mut copy_inv_ctx = ClipboardContext::new().ok();
        app.on_add_copy(move || {
            let Some(app) = weak_copy_inv.upgrade() else {
                return;
            };
            let is_code = app.get_add_form() == "code";
            let copied = copy_inv_ctx
                .as_mut()
                .is_some_and(|c| c.set_contents(app.get_add_text().to_string()).is_ok());
            show_toast(
                &weak_copy_inv,
                match (copied, is_code) {
                    (true, true) => "Code copied. Send it in any chat, or read it out.",
                    (true, false) => "Invite link copied. Send it in any chat.",
                    (false, true) => "Could not copy. Read the code out instead.",
                    (false, false) => {
                        "Could not copy the link. Cancel it and use Show code instead."
                    }
                },
            );
        });
        let weak_cancel_inv = app.as_weak();
        app.on_add_cancel(move || {
            let Some(app) = weak_cancel_inv.upgrade() else {
                return;
            };
            let who = app.get_add_for().trim().to_string();
            let what = if app.get_add_form() == "code" {
                "code"
            } else {
                "link"
            };
            if let Ok(all) = CString::new("") {
                bindings::KD_InviteCancel(all.as_ptr() as *mut i8);
            }
            show_open_invite(&app);
            show_toast(
                &weak_cancel_inv,
                &if who.is_empty() {
                    format!("Invite cancelled. The {what} stops working.")
                } else {
                    format!("Invite cancelled. The {what} for {who} stops working.")
                },
            );
        });
        // A code that the person changes is not the one that was looked up.
        let weak_edited = app.as_weak();
        app.on_peer_code_edited(move || {
            if let Some(app) = weak_edited.upgrade() {
                app.set_join_from_link(false); // else drop_join clears the field
                drop_join(&app);
                app.set_peer_code_added(false);
                app.set_peer_code_error(false);
                app.set_error_message(slint::SharedString::default());
            }
        });

        // Create/Join Room setup
        let watcher_running = Arc::new(AtomicBool::new(false));
        let disconnecting = Arc::new(AtomicBool::new(false));
        let watcher_running_disconnect = watcher_running.clone();
        let disconnecting_disconnect = disconnecting.clone();

        // Create Room handler
        let weak_create = app.as_weak();
        let watcher_running_create = watcher_running.clone();
        let downloads_create = downloads.clone();
        let save_path_create = to_save.clone();
        let current_folder_create = current_folder.clone();
        app.on_create_room_pressed(move || {
            // Read current FUSE mode at press time (user may have toggled)
            let screen = if let Some(app) = weak_create.upgrade() {
                if app.get_fuse_mode() {
                    2
                } else {
                    1
                }
            } else {
                1
            };
            connect_room(
                weak_create.clone(),
                watcher_running_create.clone(),
                downloads_create.clone(),
                save_path_create.clone(),
                current_folder_create.clone(),
                screen,
                true,
            );
        });

        // Join Room handler
        let weak_join = app.as_weak();
        let watcher_running_join = watcher_running.clone();
        let downloads_join = downloads.clone();
        let save_path_join = to_save.clone();
        let current_folder_join = current_folder.clone();
        app.on_join_room_pressed(move || {
            let screen = if let Some(app) = weak_join.upgrade() {
                if app.get_fuse_mode() {
                    2
                } else {
                    1
                }
            } else {
                1
            };
            connect_room(
                weak_join.clone(),
                watcher_running_join.clone(),
                downloads_join.clone(),
                save_path_join.clone(),
                current_folder_join.clone(),
                screen,
                false,
            );
        });

        // Connect handler (WAN mode -- auto role via fingerprint tiebreaker)
        let weak_connect = app.as_weak();
        let current_folder_connect = current_folder.clone();
        let watcher_running_connect = watcher_running.clone();
        let downloads_connect = downloads.clone();
        let save_path_connect = to_save.clone();
        app.on_connect_pressed(move || {
            let Some(app) = weak_connect.upgrade() else {
                return;
            };
            if app.get_room_action() != 0 || CHECKING_CODE.load(Ordering::SeqCst) {
                return;
            }
            // Register the pasted code first. The engine may need the relay for
            // it, so the check presses Connect again once the code took; a bad
            // code shows its sentence and nothing connects.
            if !app.get_peer_code_added()
                && resolve_peer_code(&weak_connect, true) != Resolved::Taken
            {
                return;
            }
            // An invite link or a typed code: the engine answers it and
            // connects.
            let join_fp = app.get_join_fp().to_string();
            if !join_fp.is_empty() {
                accept_invite(&app, &join_fp);
                return;
            }
            let screen = if app.get_fuse_mode() { 2 } else { 1 };
            connect_room_auto(
                weak_connect.clone(),
                watcher_running_connect.clone(),
                downloads_connect.clone(),
                save_path_connect.clone(),
                current_folder_connect.clone(),
                screen,
                None,
            );
        });

        // Handle Cancel (abort room creation/join)
        let weak_cancel = app.as_weak();
        app.on_cancel_connect_pressed(move || {
            // Cancelling the engine's own dial parks the watchdog until the
            // next session: the person's word stands over the retry loop.
            if matches!(
                DIAL.replace(Dial::Cancelled),
                Dial::Answering | Dial::Connecting
            ) {
                bindings::KD_PauseAutoConnect();
            }
            if let Some(app) = weak_cancel.upgrade() {
                app.set_room_action(0);
                app.set_status_message(slint::SharedString::default());
                app.set_error_message(slint::SharedString::default());
                drop_join(&app);
            }
            let weak_bg = weak_cancel.clone();
            std::thread::spawn(move || {
                bindings::KD_PrepareDisconnect();
                bindings::KD_ClearDiscoveredPeers();
                bindings::KD_UnmountFilesystem();
                bindings::KD_Disconnect();
                let _ = slint::invoke_from_event_loop(move || {
                    if let Some(app) = weak_bg.upgrade() {
                        app.set_room_action(0);
                        app.set_status_message(slint::SharedString::default());
                    }
                });
            });
        });

        // Handle Disconnect: warn if download in progress, then disconnect
        let weak_disconnect = app.as_weak();
        let disconnect_confirmed = Arc::new(AtomicBool::new(false));
        let disconnect_confirmed_inner = disconnect_confirmed.clone();
        app.on_disconnect_pressed(move || {
            // If downloads in progress and not yet confirmed, show warning instead
            if let Some(app) = weak_disconnect.upgrade() {
                if app.get_any_downloading()
                    && !disconnect_confirmed_inner.swap(false, Ordering::Relaxed)
                {
                    app.set_status_message(slint::SharedString::from(
                        "Download in progress. Press Disconnect again to confirm.",
                    ));
                    disconnect_confirmed_inner.store(true, Ordering::Relaxed);
                    return;
                }
            }
            disconnect_confirmed_inner.store(false, Ordering::Relaxed);

            println!("Disconnecting...");
            // Prevent double-disconnect (event timer + button click race)
            if disconnecting_disconnect.swap(true, Ordering::Relaxed) {
                return;
            }
            watcher_running_disconnect.store(false, Ordering::Relaxed);

            // Update UI immediately (we're on the UI thread, no blocking)
            if let Some(app) = weak_disconnect.upgrade() {
                drop_join(&app);
                app.set_peer_code(slint::SharedString::default());
                app.set_room_action(3); // "disconnecting", disables Create/Join buttons
                app.set_status_message(slint::SharedString::from("Disconnecting..."));
                app.set_error_message(slint::SharedString::default());
                app.set_peer_code_added(false);
                app.set_peer_code_error(false);
                app.set_current_screen(0);
            }

            // FFI cleanup in background thread (blocking calls)
            let weak_bg = weak_disconnect.clone();
            let disc_done = disconnecting_disconnect.clone();
            std::thread::spawn(move || {
                bindings::KD_PrepareDisconnect();
                bindings::KD_UnmountFilesystem();
                bindings::KD_ClearDiscoveredPeers();
                bindings::KD_Disconnect();
                let _ = slint::invoke_from_event_loop(move || {
                    disc_done.store(false, Ordering::Relaxed);
                    if let Some(app) = weak_bg.upgrade() {
                        app.set_status_message(
                            session_ended_text(false, app.get_fuse_mode()).into(),
                        );
                        session_over(&app);
                    }
                });
            });
        });

        // Handle Open Folder (FUSE mode). Open the engine's share_path from
        // KD_GetConfig (the single source of truth), not a re-derived env default:
        // opening "." (the working dir) instead of the real mount was a fresh-
        // install bug.
        let share_path = config_share_path();
        app.on_open_folder_pressed(move || {
            if share_path.is_empty() {
                eprintln!("Open Folder: no share path from the engine config");
                return;
            }
            println!("Opening folder: {}", share_path);
            #[cfg(target_os = "macos")]
            let _ = Command::new("open").arg(&share_path).spawn();
            #[cfg(target_os = "linux")]
            let _ = Command::new("xdg-open").arg(&share_path).spawn();
            #[cfg(target_os = "windows")]
            let _ = Command::new("explorer").arg(&share_path).spawn();
        });

        {
            let folder = current_folder.clone();
            let weak = app.as_weak();
            app.on_navigate_folder(move |name| {
                let mut f = folder.lock().unwrap();
                if f.is_empty() {
                    *f = name.to_string();
                } else {
                    *f = format!("{}/{}", *f, name);
                }
                if let Some(app) = weak.upgrade() {
                    app.set_current_folder(slint::SharedString::from(f.as_str()));
                }
            });
        }

        {
            let folder = current_folder.clone();
            let weak = app.as_weak();
            app.on_back_folder(move || {
                let mut f = folder.lock().unwrap();
                if let Some(pos) = f.rfind('/') {
                    *f = f[..pos].to_string();
                } else {
                    *f = String::new();
                }
                if let Some(app) = weak.upgrade() {
                    app.set_current_folder(slint::SharedString::from(f.as_str()));
                }
            });
        }

        // Handle Add File: native file picker (multi-select) → KD_AddFile. The
        // engine serves the picked path itself (share in place, as kd does).
        // The copy into the save folder that ran first doubled the disk use,
        // failed on files another program held open (os error 32) and held
        // every announce back until the copy was done.
        let weak_toast_add = app.as_weak();
        let adding = Arc::new(AtomicUsize::new(0));
        let adding_pick = adding.clone();
        app.on_add_file_pressed(move || {
            let weak = weak_toast_add.clone();
            let adding = adding_pick.clone();
            std::thread::spawn(move || {
                if let Some(paths) = rfd::FileDialog::new().pick_files() {
                    let _turning = AddingFiles::start(&weak, &adding);
                    // One call for all picked files (KD_AddFilesAs), each under
                    // its own name, as KD_AddFile names it.
                    let mut list = String::new();
                    for path in &paths {
                        let Some(name) = path.file_name() else {
                            continue;
                        };
                        list.push_str(&list_escape(&path.to_string_lossy()));
                        list.push('\t');
                        list.push_str(&list_escape(&name.to_string_lossy()));
                        list.push('\n');
                    }
                    let c_list = CString::new(list.replace('\0', "")).unwrap_or_default();
                    let res = bindings::KD_AddFilesAs(c_list.as_ptr() as *mut i8);
                    if res < paths.len() as std::os::raw::c_int {
                        eprintln!(
                            "Shared {} of {} picked files: {}",
                            res.max(0),
                            paths.len(),
                            get_last_error()
                        );
                    }
                    let count = res.max(0) as usize;
                    if count == 1 {
                        show_toast(&weak, "File shared with your friend");
                    } else if count > 1 {
                        show_toast(&weak, &format!("{} files shared with your friend", count));
                    }
                }
            });
        });

        // Handle Save File: download file by name to save path
        let downloads_save = downloads.clone();
        let save_path_save = to_save.clone();
        let weak_save_offer = app.as_weak();
        let weak_save_ui = app.as_weak();
        let offer_save = fuse_offer_pending.clone();
        app.on_save_file(move |filename| {
            let name = filename.to_string();
            let downloads = downloads_save.clone();
            let save_path = save_path_save.clone();
            let weak_offer = weak_save_offer.clone();
            let offer = offer_save.clone();

            let local_path = format!("{}/{}", save_path, name);
            // Create parent directories (handles nested paths like screenshots/foo.png)
            if let Some(parent) = Path::new(&local_path).parent() {
                if let Err(e) = std::fs::create_dir_all(parent) {
                    eprintln!("Failed to create directory {}: {}", parent.display(), e);
                    return;
                }
            }

            // Mark as downloading
            {
                let mut dl = downloads.lock().unwrap();
                dl.insert(
                    name.clone(),
                    DownloadInfo {
                        downloading: true,
                        saved: false,
                        paused: false,
                    },
                );
            }
            // Flip the card now; a small file can finish before the watcher's next tick.
            if let Some(app) = weak_save_ui.upgrade() {
                mark_row_downloading(&app.get_file_list(), &name);
                app.set_any_downloading(true);
            }

            // Download in background thread
            std::thread::spawn(move || {
                let c_name = CString::new(name.clone()).unwrap();
                let c_path = CString::new(local_path.clone()).unwrap();
                let res = bindings::KD_SaveFileByName(
                    c_name.as_ptr() as *mut i8,
                    c_path.as_ptr() as *mut i8,
                );

                let mut dl = downloads.lock().unwrap();
                if let Some(info) = dl.get_mut(&name) {
                    info.downloading = false;
                    if res == 0 {
                        info.saved = true;
                        maybe_offer_fuse(&weak_offer, &offer);
                    } else {
                        let err = get_last_error();
                        eprintln!("Download failed for {}: {}", name, err);
                    }
                }
            });
        });

        // Handle Pause/Resume: cancel active download or re-trigger save
        let downloads_pause = downloads.clone();
        let save_path_pause = to_save.clone();
        let weak_pause_offer = app.as_weak();
        let offer_pause = fuse_offer_pending.clone();
        app.on_pause_file(move |filename| {
            let name = filename.to_string();
            let mut dl = downloads_pause.lock().unwrap();
            if let Some(info) = dl.get_mut(&name) {
                if info.downloading {
                    // Pause: cancel the active download
                    info.downloading = false;
                    info.paused = true;
                    let c_name = CString::new(name.clone()).unwrap();
                    bindings::KD_CancelDownload(c_name.as_ptr() as *mut i8);
                    println!("Paused download: {}", name);
                } else if info.paused {
                    // Resume: re-trigger download (PullFile resumes from bitmap)
                    info.downloading = true;
                    info.paused = false;
                    let local_path = format!("{}/{}", save_path_pause, name);
                    let dl_clone = downloads_pause.clone();
                    let name_clone = name.clone();
                    let weak_offer = weak_pause_offer.clone();
                    let offer = offer_pause.clone();
                    std::thread::spawn(move || {
                        let c_name = CString::new(name_clone.clone()).unwrap();
                        let c_path = CString::new(local_path).unwrap();
                        let res = bindings::KD_SaveFileByName(
                            c_name.as_ptr() as *mut i8,
                            c_path.as_ptr() as *mut i8,
                        );
                        let mut dl = dl_clone.lock().unwrap();
                        if let Some(info) = dl.get_mut(&name_clone) {
                            info.downloading = false;
                            info.paused = false;
                            if res == 0 {
                                info.saved = true;
                                maybe_offer_fuse(&weak_offer, &offer);
                            } else {
                                let err = get_last_error();
                                eprintln!("Download failed for {}: {}", name_clone, err);
                            }
                        }
                    });
                    println!("Resumed download: {}", name);
                }
            }
        });

        // Handle Open File: open saved file with system handler
        let save_path_open = to_save.clone();
        app.on_open_file(move |filename| {
            let name = filename.to_string();

            // Try to get real path for local files first
            let c_name = CString::new(name.clone()).unwrap();
            let real_ptr = bindings::KD_GetLocalFileRealPath(c_name.as_ptr() as *mut i8);
            let local_path = if !real_ptr.is_null() {
                CStr::from_ptr(real_ptr).to_string_lossy().to_string()
            } else {
                format!("{}/{}", save_path_open, name)
            };
            if !std::path::Path::new(&local_path).exists() {
                println!("Open file: path does not exist: {}", local_path);
                return;
            }
            println!("Opening file: {}", local_path);

            #[cfg(target_os = "macos")]
            let _ = Command::new("open").arg(&local_path).spawn();
            #[cfg(target_os = "linux")]
            let _ = Command::new("xdg-open").arg(&local_path).spawn();
            // On Windows, `explorer file.txt` opens the folder, not the file.
            // `cmd /c start "" "path"` opens the file with its default handler.
            // Names inside folders carry "/", which no Windows name can hold.
            #[cfg(target_os = "windows")]
            let _ = Command::new("cmd")
                .args(["/c", "start", "", &local_path.replace('/', "\\")])
                .spawn();
        });

        app.on_unshare_file(move |filename| {
            let name = filename.to_string();
            let c_name = CString::new(name).unwrap();
            bindings::KD_UnshareFile(c_name.as_ptr() as *mut i8);
        });

        // Handle Save All: save every remote unsaved file
        let downloads_all = downloads.clone();
        let save_path_all = to_save.clone();
        let weak_toast_all = app.as_weak();
        let weak_offer_all = app.as_weak();
        let offer_all = fuse_offer_pending.clone();
        app.on_save_all_pressed(move || {
            // One read of the list: the per-index getters sorted every name
            // once per file, seconds on the UI thread for a large folder.
            let (remote, _) = read_all_files();
            let dl = downloads_all.lock().unwrap();
            let to_save_names: Vec<String> = remote
                .into_iter()
                .map(|(name, _)| name)
                .filter(|name| !dl.get(name).map_or(false, |d| d.saved || d.downloading))
                .collect();
            drop(dl);
            let total = to_save_names.len();
            if total == 0 {
                show_toast(&weak_toast_all, "All files already saved");
                return;
            }
            show_toast(&weak_toast_all, &format!("Downloading {} files...", total));

            let downloads = downloads_all.clone();
            let base = save_path_all.clone();
            for name in to_save_names {
                let local_path = format!("{}/{}", base, name);
                // Create parent directories (handles nested paths like screenshots/foo.png)
                if let Some(parent) = Path::new(&local_path).parent() {
                    if let Err(e) = std::fs::create_dir_all(parent) {
                        eprintln!("Failed to create directory {}: {}", parent.display(), e);
                        continue;
                    }
                }
                {
                    let mut dl = downloads.lock().unwrap();
                    dl.insert(
                        name.clone(),
                        DownloadInfo {
                            downloading: true,
                            saved: false,
                            paused: false,
                        },
                    );
                }
                let dl_clone = downloads.clone();
                let n = name.clone();
                let weak_offer = weak_offer_all.clone();
                let offer = offer_all.clone();
                std::thread::spawn(move || {
                    let c_n = CString::new(n.clone()).unwrap();
                    let c_p = CString::new(local_path.clone()).unwrap();
                    let res = bindings::KD_SaveFileByName(
                        c_n.as_ptr() as *mut i8,
                        c_p.as_ptr() as *mut i8,
                    );
                    let mut dl = dl_clone.lock().unwrap();
                    if let Some(info) = dl.get_mut(&n) {
                        info.downloading = false;
                        if res == 0 {
                            info.saved = true;
                            maybe_offer_fuse(&weak_offer, &offer);
                        } else {
                            let err = get_last_error();
                            eprintln!("Download failed for {}: {}", n, err);
                        }
                    }
                });
            }
        });

        // The header X: with a tray icon it hides the window and the app
        // keeps running; without one it quits, as the window's close button.
        let weak_exit = app.as_weak();
        let tray_present_exit = tray_present.clone();
        app.on_exit_pressed(move || {
            let Some(app) = weak_exit.upgrade() else {
                return;
            };
            if tray_present_exit.get() {
                let _ = app.hide();
                return;
            }
            app.invoke_quit_app();
        });

        // Quit (the tray menu, the X without a tray): tell the peer, unmount,
        // stop the engine, end the event loop.
        let weak_quit = app.as_weak();
        let cfg_dir_quit = cfg_dir.clone();
        app.on_quit_app(move || {
            println!("Quit, shutting down...");
            // The window goes first: the teardown below may wait for a
            // connect in flight to end, and nobody should watch it do that.
            if let Some(app) = weak_quit.upgrade() {
                let _ = app.hide();
            }
            if let Some(d) = &cfg_dir_quit {
                urlopen::forget_endpoint(d);
            }
            bindings::KD_UnmountFilesystem();
            bindings::KD_Disconnect();
            bindings::KD_Stop();
            let _ = slint::quit_event_loop();
        });

        // The window's close button: hide with a tray icon, quit without.
        let tray_present_close = tray_present.clone();
        app.window().on_close_requested(move || {
            if !tray_present_close.get() {
                let _ = slint::quit_event_loop();
            }
            slint::CloseRequestResponse::HideWindow
        });

        // Start at login is off unless the person turns it on. The OS entry is
        // the state.
        app.set_cfg_login_item(login_item::is_on());
        let weak_login = app.as_weak();
        app.on_login_item_toggled(move |on| {
            if let Err(why) = login_item::set(on) {
                if let Some(app) = weak_login.upgrade() {
                    app.set_cfg_login_item(!on);
                }
                show_toast(
                    &weak_login,
                    &format!("Could not change Start at login: {why}."),
                );
            }
        });

        // A request answered from the card or a notification button.
        let weak_answer = app.as_weak();
        app.on_answer_request(move |kind, key, accept| {
            if let Some(what) = Answer::from_parts(&kind, &key) {
                answer(&weak_answer, what, accept);
            }
        });
        {
            let weak_a = app.as_weak();
            let weak_o = app.as_weak();
            notify::init(
                move |what, accept| answer(&weak_a, what, accept),
                move || {
                    let _ = weak_o.upgrade_in_event_loop(|app| show_window(&app));
                },
            );
        }

        // The tray icon, made once the event loop runs (macOS shows nothing
        // for one made before). Its Open and Quit reach the window through
        // the event loop.
        #[cfg(any(target_os = "macos", target_os = "windows"))]
        let tray_slot: std::rc::Rc<std::cell::RefCell<Option<tray::Tray>>> =
            std::rc::Rc::new(std::cell::RefCell::new(None));
        #[cfg(any(target_os = "macos", target_os = "windows"))]
        {
            let weak_tray = app.as_weak();
            let slot = tray_slot.clone();
            let present = tray_present.clone();
            slint::Timer::single_shot(std::time::Duration::from_millis(0), move || {
                let weak_act = weak_tray.clone();
                let built = tray::build(move |action| {
                    let w = weak_act.clone();
                    let _ = slint::invoke_from_event_loop(move || {
                        if let Some(app) = w.upgrade() {
                            match action {
                                tray::Action::Open => show_window(&app),
                                tray::Action::Quit => app.invoke_quit_app(),
                                // The same path as the notification buttons and
                                // the in-app card.
                                tray::Action::Answer(what, accept) => {
                                    answer(&app.as_weak(), what, accept)
                                }
                            }
                        }
                    });
                });
                match built {
                    Some(t) => {
                        *slot.borrow_mut() = Some(t);
                        present.set(true);
                        // The header X only hides the window now: its
                        // accessible label says so.
                        if let Some(app) = weak_tray.upgrade() {
                            app.set_tray_present(true);
                        }
                    }
                    None => {
                        eprintln!("No tray icon: closing the window quits.");
                        if hidden_start {
                            if let Some(app) = weak_tray.upgrade() {
                                show_window(&app);
                            }
                        }
                    }
                }
            });
        }

        // ---- Identity & Contacts ----

        // Populate initial contact list and incognito state
        {
            let is_incognito = bindings::KD_IsIncognito() != 0;
            app.set_incognito_mode(is_incognito);
            if !is_incognito {
                app.set_contacts(slint::ModelRc::from(load_contacts_model()));
            }
        }

        let weak_incognito = app.as_weak();
        app.on_incognito_mode_toggled(move |enabled| {
            let new_fp_ptr = bindings::KD_SetIncognito(if enabled { 1 } else { 0 });
            let new_fp = if new_fp_ptr.is_null() {
                String::new()
            } else {
                CStr::from_ptr(new_fp_ptr).to_string_lossy().to_string()
            };

            if let Some(app) = weak_incognito.upgrade() {
                if !new_fp.is_empty() {
                    app.set_my_code(slint::SharedString::from(new_fp));
                }
                if enabled {
                    app.set_contacts(slint::ModelRc::default());
                } else {
                    app.set_contacts(slint::ModelRc::from(load_contacts_model()));
                }
            }
        });

        // ---- Passphrase protect & Regenerate identity ----

        {
            // Read initial passphrase-protect state from FFI (0 = disabled)
            // KD_SetPassphraseProtect with a read-side is not yet exposed;
            // default to false until the Go side adds a getter.
            app.set_passphrase_protect_enabled(false);
        }

        let weak_passphrase = app.as_weak();
        app.on_passphrase_protect_toggled(move |enabled| {
            let _ = bindings::KD_SetPassphraseProtect(if enabled { 1 } else { 0 });
            if let Some(app) = weak_passphrase.upgrade() {
                app.set_passphrase_protect_enabled(enabled);
            }
        });

        // ---- Sharing toggles (persisted to config) ----

        let weak_sro = app.as_weak();
        app.on_share_read_only_toggled(move |val| {
            if bindings::KD_SetShareReadOnly(if val { 1 } else { 0 }) != 0 {
                if let Some(app) = weak_sro.upgrade() {
                    app.set_cfg_share_read_only(!val);
                }
                show_toast(&weak_sro, "Could not save the setting.");
            }
        });

        let weak_mro = app.as_weak();
        app.on_mount_read_only_toggled(move |val| {
            if bindings::KD_SetMountReadOnly(if val { 1 } else { 0 }) != 0 {
                if let Some(app) = weak_mro.upgrade() {
                    app.set_cfg_mount_read_only(!val);
                }
                show_toast(&weak_mro, "Could not save the setting.");
            }
        });

        let weak_pm = app.as_weak();
        app.on_preserve_metadata_toggled(move |val| {
            if bindings::KD_SetPreserveMetadata(if val { 1 } else { 0 }) != 0 {
                if let Some(app) = weak_pm.upgrade() {
                    app.set_cfg_preserve_metadata(!val);
                }
                show_toast(&weak_pm, "Could not save the setting.");
            }
        });

        // ---- The other Settings values (the engine checks each one) ----

        let weak_set = app.as_weak();
        app.on_setting_changed(move |key, value| {
            let (Ok(k), Ok(v)) = (CString::new(key.as_str()), CString::new(value.trim())) else {
                return;
            };
            if bindings::KD_SetSetting(k.as_ptr() as *mut i8, v.as_ptr() as *mut i8) != 0 {
                let why = get_last_error_raw();
                if let Some(app) = weak_set.upgrade() {
                    load_settings(&app);
                }
                show_toast(&weak_set, &format!("Not saved: {}.", why));
            }
        });

        let weak_reset = app.as_weak();
        app.on_settings_reset(move || {
            if bindings::KD_ResetSettings() != 0 {
                let why = get_last_error_raw();
                show_toast(
                    &weak_reset,
                    &format!("Could not reset the settings: {}.", why),
                );
                return;
            }
            if let Some(app) = weak_reset.upgrade() {
                load_settings(&app);
            }
            show_toast(&weak_reset, "Settings are back to their defaults.");
        });

        let weak_oc = app.as_weak();
        app.on_open_config(move || {
            let path = {
                let ptr = bindings::KD_GetConfigPath();
                if ptr.is_null() {
                    return;
                }
                CStr::from_ptr(ptr).to_string_lossy().to_string()
            };
            if path.is_empty() {
                return;
            }
            // Legacy identity-only installs have no config file yet. Persist
            // the current FUSE choice once; Save writes the full template
            // with every key and its default.
            if !std::path::Path::new(&path).exists() {
                let fuse_on = weak_oc
                    .upgrade()
                    .map(|app| app.get_fuse_mode())
                    .unwrap_or(false);
                bindings::KD_SetNoFUSE(if fuse_on { 0 } else { 1 });
            }
            #[cfg(target_os = "macos")]
            let _ = Command::new("open").args(["-t", &path]).spawn();
            #[cfg(target_os = "linux")]
            let _ = Command::new("xdg-open").arg(&path).spawn();
            #[cfg(target_os = "windows")]
            let _ = Command::new("notepad").arg(&path).spawn();
        });

        // ---- Update notice ----

        let weak_chip = app.as_weak();
        app.on_open_update_page(move || {
            let (download, page) = UPDATE_LINKS.lock().unwrap().clone();
            if !download.is_empty() {
                open_url(&download);
                return;
            }
            // No download for this platform: the one-line hint, and the page
            // as the link.
            if let Some(app) = weak_chip.upgrade() {
                let hint = app.get_update_hint().to_string();
                if !hint.is_empty() {
                    show_toast(&app.as_weak(), &hint);
                }
            }
            open_url(if page.is_empty() {
                "https://keibidrop.com/install.html"
            } else {
                &page
            });
        });

        // ---- Feedback ----

        let weak_fb = app.as_weak();
        if let Ok(t) = env::var("KD_WINDOW_TITLE") {
            if !t.trim().is_empty() {
                app.set_window_title(format!("KEIBIDROP · {}", t.trim()).into());
            }
        }

        app.on_send_feedback(move |message, contact, rating, include_logs| {
            if let Some(app) = weak_fb.upgrade() {
                app.set_feedback_sending(true);
            }
            let weak = weak_fb.clone();
            let msg = message.to_string().replace('\0', "");
            let contact = contact.to_string().replace('\0', "");
            std::thread::spawn(move || {
                // 0 sent, 1 sent without the log (the endpoint refused its size).
                let res = {
                    let m = CString::new(msg).unwrap_or_default();
                    let c = CString::new(contact).unwrap_or_default();
                    bindings::KD_SendFeedback(
                        m.as_ptr() as *mut i8,
                        c.as_ptr() as *mut i8,
                        rating as std::os::raw::c_int,
                        include_logs as std::os::raw::c_int,
                    )
                };
                let ok = res == 0 || res == 1;
                if res == 1 {
                    show_toast(&weak, "Thanks. Your message was sent, without the logs.");
                } else if ok {
                    show_toast(&weak, "Thanks. Your message was sent.");
                } else {
                    show_toast(
                        &weak,
                        "Could not send. Try again, or email marius@keibisoft.com.",
                    );
                }
                let _ = slint::invoke_from_event_loop(move || {
                    if let Some(app) = weak.upgrade() {
                        app.set_feedback_sending(false);
                        if ok {
                            app.set_feedback_visible(false);
                            app.set_feedback_message("".into());
                            app.set_feedback_contact("".into());
                            app.set_feedback_rating(0);
                            app.set_feedback_include_logs(false);
                        }
                    }
                });
            });
        });

        // The newest version, off the UI thread: at start from the day's cache,
        // every 24 h, and on "Check now".
        check_update(&app.as_weak(), false);
        let update_timer = slint::Timer::default();
        {
            let weak_upd = app.as_weak();
            update_timer.start(
                slint::TimerMode::Repeated,
                std::time::Duration::from_secs(24 * 60 * 60),
                move || check_update(&weak_upd, false),
            );
            let weak_now = app.as_weak();
            app.on_check_update_now(move || check_update(&weak_now, true));
            app.on_open_winfsp_page(|| open_url("https://github.com/winfsp/winfsp"));
        }

        // ---- Teleport (FUSE) offer after the first received file ----

        {
            let body_tail = if fuse_present {
                "Turn on Teleport."
            } else if cfg!(target_os = "macos") {
                "Teleport needs macFUSE."
            } else if cfg!(target_os = "windows") {
                "Teleport needs WinFsp."
            } else {
                "Teleport needs fuse3."
            };
            app.set_fuse_offer_body(
                format!(
                    "Teleport allows you to instantly open shared files. {}",
                    body_tail
                )
                .into(),
            );
            let action = if fuse_present {
                "Turn on Teleport"
            } else if cfg!(target_os = "macos") {
                "Get macFUSE"
            } else if cfg!(target_os = "windows") {
                "Get WinFsp"
            } else {
                "Get fuse3"
            };
            app.set_fuse_offer_action(action.into());
        }

        let write_offer_marker = {
            let marker = fuse_offer_marker.clone();
            move || {
                if let Some(m) = &marker {
                    let _ = std::fs::write(m, b"done\n");
                }
            }
        };

        let weak_offer_ok = app.as_weak();
        let marker_ok = write_offer_marker.clone();
        app.on_fuse_offer_accepted(move || {
            marker_ok();
            if let Some(app) = weak_offer_ok.upgrade() {
                app.set_fuse_offer_visible(false);
                if app.get_fuse_available() {
                    app.set_fuse_mode(true);
                    bindings::KD_SetFUSEMode(1);
                    bindings::KD_SetNoFUSE(0);
                    show_toast(&weak_offer_ok, "Teleport starts at the next connection.");
                } else {
                    // Next launch mounts once the driver is installed.
                    bindings::KD_SetNoFUSE(0);
                    app.invoke_open_fuse_install();
                }
            }
        });

        let weak_offer_no = app.as_weak();
        let marker_no = write_offer_marker;
        app.on_fuse_offer_declined(move || {
            marker_no();
            if let Some(app) = weak_offer_no.upgrade() {
                app.set_fuse_offer_visible(false);
            }
        });

        let weak_connect_contact = app.as_weak();
        let watcher_running_cc = watcher_running.clone();
        let downloads_cc = downloads.clone();
        let save_path_cc = to_save.clone();
        let current_folder_cc = current_folder.clone();
        app.on_connect_to_contact(move |idx| {
            let Some(app) = weak_connect_contact.upgrade() else {
                return;
            };
            if app.get_room_action() != 0 || CHECKING_CODE.load(Ordering::SeqCst) {
                return;
            }
            let (fp_ptr, name_ptr) = (
                bindings::KD_GetContactFingerprint(idx),
                bindings::KD_GetContactName(idx),
            );
            if fp_ptr.is_null() || name_ptr.is_null() {
                return;
            }
            let fp = CStr::from_ptr(fp_ptr).to_owned();
            if fp.is_empty() {
                return;
            }
            let name = CStr::from_ptr(name_ptr).to_string_lossy().to_string();
            drop_join(&app); // a code read before this is not who is called
            let screen = if app.get_fuse_mode() { 2 } else { 1 };
            connect_room_auto(
                weak_connect_contact.clone(),
                watcher_running_cc.clone(),
                downloads_cc.clone(),
                save_path_cc.clone(),
                current_folder_cc.clone(),
                screen,
                Some((fp, name)),
            );
        });

        let weak_save_contact = app.as_weak();
        app.on_save_contact_declined(|| decline_contact_offer());

        app.on_save_peer_as_contact(move |name| {
            let name_str = name.to_string();
            if name_str.is_empty() {
                return;
            }
            let c_name = CString::new(name_str.clone()).unwrap();
            let res = bindings::KD_SaveCurrentPeerAsContact(c_name.as_ptr() as *mut i8);
            if res == 0 {
                // Auto-connect is the contacts panel's switch; saving leaves it as it was.
                let auto = config_auto_connect_peer();
                let saved_msg = if auto.eq_ignore_ascii_case(&name_str) {
                    format!(
                        "Saved as '{}'. Reconnects to {} on its own.",
                        name_str, name_str
                    )
                } else {
                    format!("Saved as '{}'", name_str)
                };
                show_toast(&weak_save_contact, &saved_msg);
                if let Some(app) = weak_save_contact.upgrade() {
                    app.set_peer_already_saved(true);
                }
            } else {
                let err = get_last_error();
                show_toast(&weak_save_contact, &format!("Error: {}", err));
            }
        });

        let weak_remove_contact = app.as_weak();
        app.on_remove_contact(move |idx| {
            let fp_ptr = bindings::KD_GetContactFingerprint(idx);
            if fp_ptr.is_null() {
                return;
            }
            let fp = CStr::from_ptr(fp_ptr).to_string_lossy().to_string();
            let c_fp = CString::new(fp).unwrap();
            bindings::KD_RemoveContact(c_fp.as_ptr() as *mut i8);
            if let Some(app) = weak_remove_contact.upgrade() {
                app.set_contacts(slint::ModelRc::from(load_contacts_model()));
            }
        });

        // Connect-on-startup: one contact at most, persisted as
        // auto_connect_peer. The watchdog arms on the next app start.
        let weak_auto = app.as_weak();
        app.on_toggle_auto_connect(move |idx| {
            let fp_ptr = bindings::KD_GetContactFingerprint(idx);
            if fp_ptr.is_null() {
                return;
            }
            let fp = CStr::from_ptr(fp_ptr).to_string_lossy().to_string();
            if fp.is_empty() {
                return;
            }
            let name_ptr = bindings::KD_GetContactName(idx);
            let name = if name_ptr.is_null() {
                String::new()
            } else {
                CStr::from_ptr(name_ptr).to_string_lossy().to_string()
            };
            let current = config_auto_connect_peer();
            let clearing =
                current == fp || (!name.is_empty() && current.eq_ignore_ascii_case(&name));
            let target = if clearing { String::new() } else { fp.clone() };
            let c_target = CString::new(target).unwrap();
            if bindings::KD_SetAutoConnectPeer(c_target.as_ptr() as *mut i8) != 0 {
                show_toast(&weak_auto, "Could not save the setting.");
                return;
            }
            if let Some(app) = weak_auto.upgrade() {
                app.set_contacts(slint::ModelRc::from(load_contacts_model()));
            }
            if clearing {
                show_toast(&weak_auto, "Auto connect is off.");
            } else {
                show_toast(
                    &weak_auto,
                    &format!("Connects to '{}' when the app starts.", name),
                );
            }
        });

        // Overlays blur the window behind them (Figma Screen 13).
        let weak_backdrop = app.as_weak();
        app.on_capture_backdrop(move || {
            if let Some(app) = weak_backdrop.upgrade() {
                install_backdrop(&app);
            }
        });

        // The help panel links to the guide with the short videos.
        app.on_open_help_url(|| {
            let url = "https://keibidrop.com/how-to-use.html";
            if cfg!(target_os = "macos") {
                let _ = Command::new("open").arg(url).spawn();
            } else if cfg!(target_os = "windows") {
                let _ = Command::new("explorer").arg(url).spawn();
            } else {
                let _ = Command::new("xdg-open").arg(url).spawn();
            }
        });

        app.on_open_fuse_install(|| {
            #[cfg(target_os = "macos")]
            let _ = Command::new("open")
                .arg("https://macfuse.github.io/")
                .spawn();
            #[cfg(target_os = "linux")]
            let _ = Command::new("xdg-open")
                .arg("https://github.com/libfuse/libfuse")
                .spawn();
            #[cfg(target_os = "windows")]
            let _ = Command::new("explorer").arg("https://winfsp.dev/").spawn();
        });

        // ── Relay tokens (settings pane) ─────────────────────────
        let weak_tokens = app.as_weak();
        app.on_tokens_add(move |code| {
            let trimmed = code.trim().to_string();
            if trimmed.is_empty() {
                return;
            }
            let c_code = CString::new(trimmed).unwrap();
            let res_ptr = bindings::KD_TokensAdd(c_code.as_ptr() as *mut i8);
            if res_ptr.is_null() {
                return;
            }
            let res = CStr::from_ptr(res_ptr).to_string_lossy().to_string();
            let mut ok = false;
            let mut gb = String::new();
            let mut err = String::new();
            for line in res.lines() {
                if let Some((k, v)) = line.split_once('=') {
                    match k {
                        "ok" => ok = v == "1",
                        "gb" => gb = v.to_string(),
                        "err" => err = v.to_string(),
                        _ => {}
                    }
                }
            }
            if let Some(app) = weak_tokens.upgrade() {
                if ok {
                    app.set_tokens_add_result(slint::SharedString::from(format!(
                        "Added {} GiB. Keep the code somewhere safe, it works like cash.",
                        gb
                    )));
                } else {
                    app.set_tokens_add_result(slint::SharedString::from(format!(
                        "Not added: {}",
                        err
                    )));
                }
                refresh_tokens_status(&app);
            }
        });
        app.on_tokens_buy(|| {
            // Claim-carrying URL: the core polls /collect and adds the code
            // itself after payment; a tokens_added event confirms it.
            let mut url = String::from("https://tokens.keibidrop.com/buy");
            let ptr = bindings::KD_TokensBuyStart();
            if !ptr.is_null() {
                let s = CStr::from_ptr(ptr).to_string_lossy().to_string();
                if let Some(u) = s.strip_prefix("url=") {
                    url = u.trim().to_string();
                }
            }
            #[cfg(target_os = "macos")]
            let _ = Command::new("open").arg(&url).spawn();
            #[cfg(target_os = "linux")]
            let _ = Command::new("xdg-open").arg(&url).spawn();
            #[cfg(target_os = "windows")]
            let _ = Command::new("explorer").arg(&url).spawn();
        });

        // ── Saved Files Browser (Screen 3) ───────────────────────
        let saved_current_folder: Arc<Mutex<String>> = Arc::new(Mutex::new(String::new()));

        // Scan on startup to show "Saved Files" button if files exist
        {
            let files = scan_save_folder(&to_save, "");
            let model = std::rc::Rc::new(slint::VecModel::from(files));
            app.set_saved_file_list(slint::ModelRc::from(model));
        }

        // Navigate to Screen 3
        let weak_view = app.as_weak();
        let save_path_view = to_save.clone();
        let saved_folder_view = saved_current_folder.clone();
        app.on_view_saved_files(move || {
            saved_folder_view.lock().unwrap().clear();
            if let Some(app) = weak_view.upgrade() {
                app.set_saved_current_folder(slint::SharedString::default());
                let files = scan_save_folder(&save_path_view, "");
                let model = std::rc::Rc::new(slint::VecModel::from(files));
                app.set_saved_file_list(slint::ModelRc::from(model));
                app.set_current_screen(3);
            }
        });

        // Back to connect screen
        let weak_back = app.as_weak();
        app.on_back_to_connect(move || {
            if let Some(app) = weak_back.upgrade() {
                app.set_current_screen(0);
            }
        });

        // Delete a saved file
        let weak_del = app.as_weak();
        let save_path_del = to_save.clone();
        let saved_folder_del = saved_current_folder.clone();
        let weak_toast_del = app.as_weak();
        app.on_delete_file(move |filename| {
            let name = filename.to_string();
            let folder = saved_folder_del.lock().unwrap().clone();
            let full_path = format!("{}/{}", save_path_del, name);

            let ok = if Path::new(&full_path).is_dir() {
                std::fs::remove_dir_all(&full_path).is_ok()
            } else {
                std::fs::remove_file(&full_path).is_ok()
            };

            if !ok {
                eprintln!("Failed to delete: {}", full_path);
                show_toast(&weak_toast_del, "Could not delete file");
            }

            refresh_saved_files(&weak_del, &save_path_del, &folder);
        });

        // Open save folder in system file manager
        let save_path_open_sf = to_save.clone();
        app.on_open_save_folder(move || {
            let _ = std::fs::create_dir_all(&save_path_open_sf);
            #[cfg(target_os = "macos")]
            let _ = Command::new("open").arg(&save_path_open_sf).spawn();
            #[cfg(target_os = "linux")]
            let _ = Command::new("xdg-open").arg(&save_path_open_sf).spawn();
            #[cfg(target_os = "windows")]
            let _ = Command::new("explorer").arg(&save_path_open_sf).spawn();
        });

        // Navigate into a subfolder in saved files
        let weak_nav = app.as_weak();
        let save_path_nav = to_save.clone();
        let saved_folder_nav = saved_current_folder.clone();
        app.on_navigate_saved_folder(move |name| {
            let mut f = saved_folder_nav.lock().unwrap();
            if f.is_empty() {
                *f = name.to_string();
            } else {
                *f = format!("{}/{}", *f, name);
            }
            let folder = f.clone();
            drop(f);
            if let Some(app) = weak_nav.upgrade() {
                app.set_saved_current_folder(slint::SharedString::from(folder.as_str()));
            }
            refresh_saved_files(&weak_nav, &save_path_nav, &folder);
        });

        // Navigate back one level in saved files
        let weak_back_sf = app.as_weak();
        let save_path_back_sf = to_save.clone();
        let saved_folder_back = saved_current_folder.clone();
        app.on_back_saved_folder(move || {
            let mut f = saved_folder_back.lock().unwrap();
            if let Some(pos) = f.rfind('/') {
                *f = f[..pos].to_string();
            } else {
                *f = String::new();
            }
            let folder = f.clone();
            drop(f);
            if let Some(app) = weak_back_sf.upgrade() {
                app.set_saved_current_folder(slint::SharedString::from(folder.as_str()));
            }
            refresh_saved_files(&weak_back_sf, &save_path_back_sf, &folder);
        });

        // Drag-and-drop: intercept winit events for OS file drops
        let weak_dnd = app.as_weak();
        let adding_drop = adding.clone();
        let sized = std::cell::Cell::new(false);
        #[allow(deprecated)]
        app.window()
            .on_winit_window_event(move |_slint_window, event| {
                use slint::winit_030::winit;
                // The first event means the window exists: size it for its
                // screen.
                if !sized.get() {
                    if let Some(app) = weak_dnd.upgrade() {
                        sized.set(true);
                        first_size(&app);
                    }
                }
                match event {
                    winit::event::WindowEvent::Resized(size) => {
                        if let Some(app) = weak_dnd.upgrade() {
                            fit_zoom(&app, *size);
                        }
                        WinitWindowEventResult::Propagate
                    }
                    // Another screen: the adapter applies its factor, then the
                    // zoom goes back on.
                    winit::event::WindowEvent::ScaleFactorChanged { .. } => {
                        let weak = weak_dnd.clone();
                        slint::Timer::single_shot(std::time::Duration::ZERO, move || {
                            if let Some(app) = weak.upgrade() {
                                refit(&app);
                            }
                        });
                        WinitWindowEventResult::Propagate
                    }
                    winit::event::WindowEvent::HoveredFile(_path) => {
                        if let Some(app) = weak_dnd.upgrade() {
                            app.set_drag_hovering(true);
                        }
                        WinitWindowEventResult::Propagate
                    }
                    winit::event::WindowEvent::HoveredFileCancelled => {
                        if let Some(app) = weak_dnd.upgrade() {
                            app.set_drag_hovering(false);
                        }
                        WinitWindowEventResult::Propagate
                    }
                    winit::event::WindowEvent::DroppedFile(path) => {
                        // The Teleport screen has no grid: a toast shows the
                        // drop.
                        let mut on_teleport = false;
                        if let Some(app) = weak_dnd.upgrade() {
                            app.set_drag_hovering(false);
                            on_teleport = app.get_current_screen() == 2;
                        }
                        let path_str = path.to_string_lossy().to_string();
                        println!("File dropped: {}", path_str);
                        let path = path.to_path_buf();
                        // Started here, before the thread: the ring keeps
                        // turning from the hover straight into the add.
                        let turning = AddingFiles::start(&weak_dnd, &adding_drop);
                        let weak_toast = weak_dnd.clone();
                        // Shared in place: the engine serves the dropped path,
                        // as kd and the FUSE mount do. A copy would double disk
                        // use and fail on open files.
                        std::thread::spawn(move || {
                            let _turning = turning;
                            let mut shared = false;
                            if path.is_dir() {
                                let dir_name = path
                                    .file_name()
                                    .map(|n| n.to_string_lossy().to_string())
                                    .unwrap_or_default();
                                // One call for the whole folder
                                // (KD_AddFilesAs): the engine announces it in
                                // batches.
                                let mut list = String::new();
                                let mut count = 0usize;
                                for entry in walkdir(&path) {
                                    if entry.is_file() {
                                        let rel = entry.strip_prefix(&path).unwrap_or(&entry);
                                        // Component-wise join: the peer gets
                                        // "/" on Windows too, not a name with
                                        // "\" inside.
                                        let rel: Vec<String> = rel
                                            .iter()
                                            .map(|c| c.to_string_lossy().to_string())
                                            .collect();
                                        let remote_name = format!("{}/{}", dir_name, rel.join("/"));
                                        if is_hidden_path(&remote_name) {
                                            continue;
                                        }
                                        list.push_str(&list_escape(&entry.to_string_lossy()));
                                        list.push('\t');
                                        list.push_str(&list_escape(&remote_name));
                                        list.push('\n');
                                        count += 1;
                                    }
                                }
                                let c_list =
                                    CString::new(list.replace('\0', "")).unwrap_or_default();
                                let res = bindings::KD_AddFilesAs(c_list.as_ptr() as *mut i8);
                                shared = res > 0;
                                if res < count as std::os::raw::c_int {
                                    eprintln!(
                                        "Shared {} of {} files from {}: {}",
                                        res.max(0),
                                        count,
                                        path_str,
                                        get_last_error()
                                    );
                                } else {
                                    println!("Shared {} files from {}", res, path_str);
                                }
                            } else {
                                let c_path = CString::new(path_str.clone()).unwrap();
                                let res = bindings::KD_AddFile(c_path.as_ptr() as *mut i8);
                                if res != 0 {
                                    let err = get_last_error();
                                    eprintln!("Failed to add dropped file: {}", err);
                                } else {
                                    println!("Dropped file added: {}", path_str);
                                    shared = true;
                                }
                            }
                            // Dropping still works with Teleport; the folder is
                            // the way we suggest.
                            if on_teleport && shared {
                                show_toast(
                                    &weak_toast,
                                    "Shared with your friend. Tip: use the Teleport Folder.",
                                );
                            }
                        });
                        WinitWindowEventResult::Propagate
                    }
                    _ => WinitWindowEventResult::Propagate,
                }
            });

        // Contact presence polling timer: refreshes online dots every 10s.
        // KD_GetContactOnline is one relay HTTP round trip per contact
        // (10s client timeout), so the checks run OFF the UI thread. On
        // the UI thread they froze every click for seconds per tick.
        let presence_in_flight = Arc::new(AtomicBool::new(false));
        let _contact_timer = {
            let timer = slint::Timer::default();
            let weak_ct = app.as_weak();
            let in_flight = presence_in_flight.clone();
            timer.start(
                slint::TimerMode::Repeated,
                std::time::Duration::from_secs(10),
                move || {
                    let Some(app) = weak_ct.upgrade() else { return };
                    if app.get_incognito_mode() || app.get_current_screen() != 0 {
                        return;
                    }
                    if in_flight.swap(true, Ordering::SeqCst) {
                        return;
                    }
                    let weak_bg = weak_ct.clone();
                    let in_flight_bg = in_flight.clone();
                    std::thread::spawn(move || {
                        let count = bindings::KD_GetContactCount();
                        if count > 0 {
                            let auto_peer = config_auto_connect_peer();
                            let mut contacts = Vec::new();
                            for i in 0..count {
                                let name_ptr = bindings::KD_GetContactName(i);
                                let fp_ptr = bindings::KD_GetContactFingerprint(i);
                                let online = bindings::KD_GetContactOnline(i) != 0;
                                let name = if name_ptr.is_null() {
                                    String::new()
                                } else {
                                    CStr::from_ptr(name_ptr).to_string_lossy().to_string()
                                };
                                let fp = if fp_ptr.is_null() {
                                    String::new()
                                } else {
                                    CStr::from_ptr(fp_ptr).to_string_lossy().to_string()
                                };
                                if !name.is_empty() {
                                    let auto = !auto_peer.is_empty()
                                        && (auto_peer == fp
                                            || auto_peer.eq_ignore_ascii_case(&name));
                                    let truncated_fp = if fp.len() > 16 {
                                        format!("{}...", &fp[..16])
                                    } else {
                                        fp.clone()
                                    };
                                    contacts.push(ContactInfo {
                                        name: slint::SharedString::from(name),
                                        fingerprint: slint::SharedString::from(truncated_fp),
                                        online,
                                        auto_connect: auto,
                                    });
                                }
                            }
                            let _ = slint::invoke_from_event_loop(move || {
                                if let Some(app) = weak_bg.upgrade() {
                                    let model = std::rc::Rc::new(slint::VecModel::from(contacts));
                                    app.set_contacts(slint::ModelRc::from(model));
                                }
                            });
                        }
                        in_flight_bg.store(false, Ordering::SeqCst);
                    });
                },
            );
            timer
        };

        // Session state timer: one line of truth for the connected screens,
        // polled every second from the engine (the same words kd status shows).
        let _state_timer = {
            let timer = slint::Timer::default();
            let weak_state = app.as_weak();
            let disconnecting_state = disconnecting.clone();
            let watcher_running_state = watcher_running.clone();
            let downloads_state = downloads.clone();
            let to_save_state = to_save.clone();
            let current_folder_state = current_folder.clone();
            #[cfg(any(target_os = "macos", target_os = "windows"))]
            let tray_status = tray_slot.clone();
            timer.start(
                slint::TimerMode::Repeated,
                std::time::Duration::from_secs(1),
                move || {
                    let Some(app) = weak_state.upgrade() else {
                        return;
                    };
                    let p = bindings::KD_SessionStateLine();
                    if p.is_null() {
                        return;
                    }
                    let line = CStr::from_ptr(p).to_string_lossy().to_string();
                    libc::free(p as *mut libc::c_void);
                    let mut parts = line.split('\t');
                    let state = parts.next().unwrap_or("").to_string();
                    let text = parts.next().unwrap_or("").to_string();
                    // The tray shows the engine's tray model (KD_TrayModel);
                    // the menu is rebuilt only when one of its lines changed
                    // (tray.rs).
                    #[cfg(any(target_os = "macos", target_os = "windows"))]
                    if let Some(t) = tray_status.borrow().as_ref() {
                        let p = bindings::KD_TrayModel();
                        if !p.is_null() {
                            let json = CStr::from_ptr(p).to_string_lossy().to_string();
                            libc::free(p as *mut libc::c_void);
                            t.show(&json);
                        }
                    }
                    let _mount_ready = parts.next().unwrap_or("");
                    let recv: u64 = parts.next().and_then(|v| v.parse().ok()).unwrap_or(0);
                    let sent: u64 = parts.next().and_then(|v| v.parse().ok()).unwrap_or(0);
                    // The free relay lane is slowing a transfer down right now.
                    let throttled = parts.next() == Some("true");
                    if app.get_current_screen() == 0 {
                        show_open_invite(&app); // an invite that expired goes from the screen
                                                // The connect screen mirrors a connect the engine runs on
                                                // its own. The manual paths own room_action while they
                                                // run and land the screen themselves.
                        let engine = if disconnecting_state.load(Ordering::Relaxed) {
                            "idle"
                        } else {
                            state.as_str()
                        };
                        let mut dial = DIAL.get();
                        let show = dial.look(engine, app.get_room_action() != 0);
                        DIAL.set(dial);
                        match show {
                            Show::Same => {}
                            Show::Connecting => {
                                if app.get_room_action() == 0 {
                                    app.set_room_action(1);
                                    app.set_error_message(slint::SharedString::default());
                                    app.set_status_message(slint::SharedString::default());
                                }
                                app.set_connect_status(slint::SharedString::from(text.clone()));
                            }
                            Show::Session => {
                                let target = if app.get_fuse_mode() { 2 } else { 1 };
                                let weak = weak_state.clone();
                                let running = watcher_running_state.clone();
                                let downloads = downloads_state.clone();
                                let save_path = to_save_state.clone();
                                let current_folder = current_folder_state.clone();
                                std::thread::spawn(move || {
                                    finish_connect_ui(
                                        weak,
                                        running,
                                        downloads,
                                        save_path,
                                        current_folder,
                                        target,
                                    );
                                });
                            }
                            Show::Ended => {
                                app.set_room_action(0);
                                app.set_connect_status(slint::SharedString::default());
                            }
                        }
                        // Idle in Local mode, nearby list showing: wait for a
                        // tap. KD_ListenLAN is a no-op while a listen runs.
                        if should_listen_lan(
                            &state,
                            app.get_current_screen(),
                            app.get_room_action(),
                            LOCAL_MODE.load(Ordering::Relaxed),
                        ) {
                            bindings::KD_ListenLAN();
                        }
                        return;
                    }
                    app.set_session_state(slint::SharedString::from(state));
                    app.set_session_state_text(slint::SharedString::from(text));
                    app.set_throughput_text(slint::SharedString::from(throughput_label(
                        recv, sent,
                    )));
                    app.set_relay_throttled(throttled);
                },
            );
            timer
        };

        // Event polling timer: runs on UI thread, independent of file watcher.
        // This ensures disconnect/health events are always processed even when
        // the file watcher thread has stopped or hasn't started yet.
        let arrived_files: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
        // The request card, fed from the engine's lists every second and at
        // once on a request event, so a request that came while the window
        // was hidden shows when it opens.
        let card_queue = std::rc::Rc::new(std::cell::RefCell::new(Queue::default()));
        {
            let weak = app.as_weak();
            let q = card_queue.clone();
            app.on_request_set_aside(move |kind, key| {
                if let (Some(app), Some(what)) = (weak.upgrade(), Answer::from_parts(&kind, &key)) {
                    q.borrow_mut().set_aside(what);
                    refresh_request_card(&app, &q);
                }
            });
        }
        let _card_timer = {
            let timer = slint::Timer::default();
            let weak = app.as_weak();
            let q = card_queue.clone();
            timer.start(
                slint::TimerMode::Repeated,
                std::time::Duration::from_secs(1),
                move || {
                    if let Some(app) = weak.upgrade() {
                        refresh_request_card(&app, &q);
                    }
                },
            );
            timer
        };
        let _event_timer = {
            let timer = slint::Timer::default();
            let weak_evt = app.as_weak();
            let card_evt = card_queue.clone();
            let disconnecting_evt = disconnecting.clone();
            let watcher_running_evt = watcher_running.clone();
            let arrived_files = arrived_files.clone();
            let reminder_dir_evt = reminder_dir.clone();
            // One "away" notification per outage, cleared by the reconnect.
            let away_notified = std::rc::Rc::new(std::cell::Cell::new(false));
            timer.start(
                slint::TimerMode::Repeated,
                std::time::Duration::from_millis(200),
                move || {
                    // Arrivals print as one line per tick: a folder from the peer
                    // is one event per file, and a line each held this, the UI
                    // thread, for thousands of terminal writes.
                    let mut arrivals = 0usize;
                    let mut first_arrival = String::new();
                    loop {
                        let evt_ptr = bindings::KD_PollEvent();
                        if evt_ptr.is_null() {
                            break;
                        }
                        let evt = CStr::from_ptr(evt_ptr).to_string_lossy().to_string();
                        libc::free(evt_ptr as *mut libc::c_void);
                        if let Some(name) = evt.strip_prefix("file_arrived:") {
                            if arrivals == 0 {
                                first_arrival = name.to_string();
                            }
                            arrivals += 1;
                        } else {
                            println!("[Event] {}", evt);
                        }

                        // Identity error (failed to load, using ephemeral)
                        if evt.starts_with("identity_error:") {
                            let why = evt.trim_start_matches("identity_error:");
                            if let Some(app) = weak_evt.upgrade() {
                                app.set_error_message(slint::SharedString::from(format!(
                                    "KeibiDrop could not save your code, so you get a new one at the next start. ({why})"
                                )));
                            }
                        }

                        // Connect-on-startup failed (was silent before)
                        if let Some(msg) = evt.strip_prefix("auto_connect_error:") {
                            show_toast(&weak_evt, &format!("Auto connect is off: {}", msg));
                        }

                        // Connection mode events
                        if evt.starts_with("connection_mode:") {
                            let mode = evt.trim_start_matches("connection_mode:");
                            if let Some(app) = weak_evt.upgrade() {
                                app.set_connection_mode(slint::SharedString::from(mode));
                            }
                        }

                        // Connect status events: the engine's progress words
                        // while a connect runs, or why an accept or a pairing
                        // failed. A cancel is the person's own press.
                        if let Some(status) = evt
                            .strip_prefix("connect_status:")
                            .filter(|s| !s.ends_with("connect cancelled"))
                        {
                            if let Some(app) = weak_evt.upgrade() {
                                let mut dial = DIAL.get();
                                if app.get_current_screen() == 0
                                    && dial.ends_with_words(&engine_state().0, app.get_room_action() != 0)
                                {
                                    connect_ended(&app, &humanize_error(status));
                                } else {
                                    app.set_connect_status(match status {
                                        "peer_not_ready" => {
                                            "Your friend is not there yet. Make sure they pressed Connect.".into()
                                        }
                                        // The engine's progress words say "peer".
                                        s => s.replace("peer", "friend").into(),
                                    });
                                }
                            }
                        }

                        // A friend wants to connect or sends files; the
                        // notification carries Accept and Decline.
                        // invite_answered says who took our invite.
                        if evt.starts_with("connect_request:") || evt.starts_with("transfer_offer:") {
                            if let Some(app) = weak_evt.upgrade() {
                                refresh_request_card(&app, &card_evt);
                            }
                        }
                        if let Some(rest) = evt.strip_prefix("connect_request:") {
                            let (fp, name) = rest.split_once(':').unwrap_or((rest, ""));
                            let who = if name.is_empty() { request_name(fp) } else { name.to_string() };
                            show_toast(&weak_evt, &format!("{who} wants to connect."));
                            notify::ask(
                                &Answer::Request(fp.to_string()),
                                &format!("{who} wants to connect"),
                                &connect_request_body(&safety_words(fp), &own_safety_words()),
                            );
                        } else if let Some(rest) = evt.strip_prefix("transfer_offer:") {
                            let mut parts = rest.splitn(3, ':');
                            let fp = parts.next().unwrap_or("");
                            let count: u64 = parts.next().and_then(|v| v.parse().ok()).unwrap_or(0);
                            let bytes: u64 = parts.next().and_then(|v| v.parse().ok()).unwrap_or(0);
                            // A send that knocked before a session is a request
                            // from fp; one in a session is the offer, by its id.
                            let named = if requests().iter().any(|r| r.fingerprint == fp) {
                                Some((Answer::Request(fp.to_string()), count, bytes))
                            } else {
                                offer_now()
                                    .filter(|o| o.from == fp && !o.accepted)
                                    .map(|o| (Answer::Offer(o.id), o.count, o.bytes))
                            };
                            if let Some((what, count, bytes)) = named {
                                let line = format!("{} is sending {}", request_name(fp), files_label(count, bytes));
                                show_toast(&weak_evt, &format!("{line}."));
                                notify::ask(&what, &line, "Accept to save them in your inbox folder.");
                            }
                        } else if let Some(rest) = evt.strip_prefix("invite_answered:") {
                            let (head, auto) = rest.rsplit_once(':').unwrap_or((rest, "0"));
                            let name = head.split_once(':').map(|(_, n)| n).unwrap_or("");
                            let who = if name.is_empty() { "A friend" } else { name };
                            show_toast(
                                &weak_evt,
                                &if auto == "1" {
                                    format!("{who} joined and is connecting.")
                                } else {
                                    format!("{who} joined your invite.")
                                },
                            );
                            let _ = weak_evt.upgrade_in_event_loop(|app| show_open_invite(&app));
                        } else if let Some(count) = evt.strip_prefix("transfer_done:") {
                            let msg = format!(
                                "{} received in your inbox folder.",
                                files_label(count.parse().unwrap_or(0), 0)
                            );
                            show_toast(&weak_evt, &msg);
                            system_notify(&msg);
                        } else if let Some(rest) = evt.strip_prefix("transfer_failed:") {
                            let why = rest.split_once(':').map(|(_, w)| w).unwrap_or(rest);
                            show_toast(&weak_evt, &format!("A file did not arrive: {}", humanize_error(why)));
                        } else if let Some(why) = evt.strip_prefix("send_failed:") {
                            let msg = send_failed_message(why, LOCAL_MODE.load(Ordering::Relaxed));
                            show_toast(&weak_evt, &msg);
                            system_notify(&msg);
                        }

                        // The volume went away under a live session; the engine
                        // remounts it and says when it is back. The peer's session
                        // is untouched either way.
                        if evt.starts_with("mount_gone:") {
                            show_toast(&weak_evt, "The Teleport Folder closed. Opening it again.");
                            system_notify("The Teleport Folder closed. Opening it again.");
                        } else if evt.starts_with("mount_back:") {
                            show_toast(&weak_evt, "The Teleport Folder is back.");
                            system_notify("The Teleport Folder is back.");
                        } else if let Some(reason) = evt.strip_prefix("mount_failed:") {
                            show_toast(&weak_evt, "The Teleport Folder could not open again.");
                            system_notify(&format!(
                                "The Teleport Folder could not open again ({}). Files still arrive in the save folder.",
                                reason
                            ));
                        } else if let Some(text) = evt.strip_prefix("teleport_switched:") {
                            // The engine's own sentence: whose files the folder shows
                            // now, and when the last friend's come back.
                            show_toast(&weak_evt, text);
                            system_notify(text);
                        } else if let Some(free_mb) = evt.strip_prefix("disk_low:") {
                            // The engine says it once per crossing; reads that
                            // need bytes from the peer fail until space is freed.
                            show_toast(&weak_evt, "The save folder's disk is almost full.");
                            system_notify(&format!(
                                "The save folder's disk is almost full ({} MB free). Files from your friend pause until space is freed.",
                                free_mb
                            ));
                        } else if evt.starts_with("disk_ok:") {
                            show_toast(&weak_evt, "The save folder's disk has space again.");
                        }

                        // File arrival notifications
                        if evt.starts_with("file_arrived:") {
                            let parts: Vec<&str> = evt.splitn(3, ':').collect();
                            if parts.len() >= 2 {
                                let name = parts[1];
                                if !is_hidden_file(name) {
                                    arrived_files.lock().unwrap().push(name.to_string());
                                }
                            }
                        }

                        if let Some(notice) = evt
                            .strip_prefix("relay_busy:")
                            .or_else(|| evt.strip_prefix("relay_slow:"))
                        {
                            // Server-supplied copy for relay_busy, the engine's
                            // for relay_slow: the client just shows it. The
                            // toast is short-lived; the system notification is
                            // the reminder, at most once per six hours.
                            show_toast(&weak_evt, notice);
                            if reminder_due(
                                &reminder_dir_evt,
                                "relay",
                                std::time::Duration::from_secs(6 * 3600),
                            ) {
                                system_notify(notice);
                            }
                            if let Some(app) = weak_evt.upgrade() {
                                refresh_tokens_status(&app);
                            }
                        } else if evt.starts_with("tokens_exhausted:") {
                            show_toast(
                                &weak_evt,
                                "Relay credit ran out. This transfer continues on the free tier.",
                            );
                            if let Some(app) = weak_evt.upgrade() {
                                refresh_tokens_status(&app);
                            }
                        } else if evt.starts_with("tokens_chain_done:") {
                            show_toast(
                                &weak_evt,
                                "Pack used up. Your next pack takes over on the next connection.",
                            );
                            if let Some(app) = weak_evt.upgrade() {
                                refresh_tokens_status(&app);
                            }
                        } else if let Some(gb) = evt.strip_prefix("tokens_added:") {
                            let msg = format!("Relay credit added: {gb} GiB. You are set.");
                            show_toast(&weak_evt, &msg);
                            // The purchase lands while the person is in the browser, paying.
                            system_notify(&msg);
                            if let Some(app) = weak_evt.upgrade() {
                                refresh_tokens_status(&app);
                            }
                        } else if let Some(gb) = evt.strip_prefix("tokens_in_use:") {
                            show_toast(
                                &weak_evt,
                                &format!("Paid priority active. This transfer uses your relay credit ({gb} GiB left)."),
                            );
                            if let Some(app) = weak_evt.upgrade() {
                                refresh_tokens_status(&app);
                            }
                        } else if let Some(gb) = evt.strip_prefix("tokens_low:") {
                            show_toast(
                                &weak_evt,
                                &format!("Relay credit is low: {gb} GiB left. Top up in Settings, Relay credit, or at tokens.keibidrop.com/buy."),
                            );
                            if let Some(app) = weak_evt.upgrade() {
                                refresh_tokens_status(&app);
                            }
                        } else if let Some(gb) = evt.strip_prefix("tokens_critical:") {
                            show_toast(
                                &weak_evt,
                                &format!("Almost out of relay credit ({gb} GiB left). Transfers will fall back to the free tier and can be slower when the relay is busy."),
                            );
                            if let Some(app) = weak_evt.upgrade() {
                                refresh_tokens_status(&app);
                            }
                        }

                        if evt.starts_with("resuming_downloads:") {
                            let count = evt.trim_start_matches("resuming_downloads:");
                            if let Some(app) = weak_evt.upgrade() {
                                app.set_status_message(slint::SharedString::from(
                                    format!("Resuming {} download(s)...", count),
                                ));
                            }
                        } else if evt.starts_with("reconnecting:") {
                            if !away_notified.replace(true) {
                                let text = engine_state().1;
                                system_notify(if text.is_empty() {
                                    "The other side is away. Reconnecting."
                                } else {
                                    &text
                                });
                            }
                        } else if evt.starts_with("reconnected:") {
                            if let Some(app) = weak_evt.upgrade() {
                                app.set_status_message(slint::SharedString::from("Reconnected"));
                            }
                            if away_notified.replace(false) {
                                system_notify("Reconnected.");
                            }
                        }

                        let is_disconnect = event_ends_the_session(&evt);
                        if is_disconnect {
                            println!(
                                "[Event] Disconnect detected ({}), cleaning up...",
                                evt
                            );
                            // Prevent double-disconnect
                            if disconnecting_evt.swap(true, Ordering::Relaxed) {
                                break;
                            }
                            watcher_running_evt.store(false, Ordering::Relaxed);

                            let teleport =
                                weak_evt.upgrade().is_some_and(|app| app.get_fuse_mode());
                            let friend_left = evt.starts_with("peer_disconnected:");
                            let msg = if friend_left {
                                session_ended_text(true, teleport)
                            } else {
                                "Connection lost"
                            };
                            away_notified.set(false);
                            system_notify(if friend_left {
                                msg
                            } else {
                                "Gave up reconnecting. Connect again from the app."
                            });

                            // Update UI immediately (we're on the UI thread)
                            if let Some(app) = weak_evt.upgrade() {
                                drop_join(&app);
                                app.set_peer_code(slint::SharedString::default());
                                app.set_room_action(3);
                                app.set_status_message(slint::SharedString::from(msg));
                                app.set_error_message(slint::SharedString::default());
                                app.set_peer_code_added(false);
                                app.set_peer_code_error(false);
                                app.set_current_screen(0);
                            }

                            // FFI cleanup in background thread
                            let weak_bg = weak_evt.clone();
                            let disc_done = disconnecting_evt.clone();
                            std::thread::spawn(move || {
                                bindings::KD_PrepareDisconnect();
                                bindings::KD_UnmountFilesystem();
                                bindings::KD_ClearDiscoveredPeers();
                                bindings::KD_Disconnect();
                                let _ = slint::invoke_from_event_loop(move || {
                                    disc_done.store(false, Ordering::Relaxed);
                                    // The notice (session_ended_text) stays
                                    // until the next connect.
                                    if let Some(app) = weak_bg.upgrade() {
                                        session_over(&app);
                                    }
                                });
                            });
                            break;
                        }
                    }

                    match arrivals {
                        0 => {}
                        1 => println!("[Event] file_arrived:{}", first_arrival),
                        n => println!("[Event] file_arrived: {} files, first {}", n, first_arrival),
                    }

                    // Send batched notification for files that arrived this tick
                    let mut files = arrived_files.lock().unwrap();
                    if !files.is_empty() {
                        let count = files.len();
                        let body = if count == 1 {
                            format!("{}", files[0])
                        } else if count <= 3 {
                            files.join(", ")
                        } else {
                            format!("{} files received", count)
                        };
                        files.clear();
                        drop(files);
                        system_notify(&body);
                    }
                },
            );
            timer
        };

        // Run the UI loop until Quit: with a tray icon the window may hide and
        // the app keeps running. A login item starts it hidden.
        let tray_possible = cfg!(any(target_os = "macos", target_os = "windows"));
        if !(hidden_start && tray_possible) {
            if let Err(e) = app.show() {
                restart_with_software_renderer(e);
            }
        }
        if let Err(e) = slint::run_event_loop_until_quit() {
            restart_with_software_renderer(e);
        }
        drop(send_timer);
        drop(update_timer);
        let _ = app.hide();
        if let Some(d) = &cfg_dir {
            urlopen::forget_endpoint(d);
        }

        // Cleanup
        bindings::KD_Stop();
        println!("KeibiDrop stopped.");
    }
}

#[cfg(test)]
mod list_tests {
    use super::{is_hidden_path, list_escape, list_unescape};

    // The list lines between the app and the engine keep every name whole,
    // a Windows path with its backslashes too (rustbridge listEscape).
    #[test]
    fn list_names_round_trip() {
        for name in [
            "plain.txt",
            r"C:\Users\alice\Desktop\Holiday\photo 1.png",
            "tab\there",
            "line\nbreak",
            r"trailing\",
        ] {
            let escaped = list_escape(name);
            assert!(
                !escaped.contains('\t') && !escaped.contains('\n'),
                "{escaped:?}"
            );
            assert_eq!(list_unescape(&escaped), name);
        }
        // What Go's listEscape writes for a Windows path.
        assert_eq!(list_unescape(r"C:\\Users\\x"), r"C:\Users\x");
    }

    // A hidden file stays hidden inside a folder, not only at the top.
    #[test]
    fn hidden_by_own_name_inside_folders() {
        assert!(is_hidden_path(".DS_Store"));
        assert!(is_hidden_path("Holiday/.DS_Store"));
        assert!(is_hidden_path("a/b/Thumbs.db"));
        assert!(is_hidden_path("x/.fseventsd/fseventsd-uuid"));
        assert!(!is_hidden_path("Holiday/photo 1.png"));
    }

    // Saved Files: a card acts on its whole name and shows the name inside
    // the open folder; folders group by "/" on every platform.
    #[test]
    fn saved_cards_show_the_name_inside_the_folder() {
        let base = std::env::temp_dir().join(format!("kd-scan-{}", std::process::id()));
        let deep = base.join("Projects").join("2025 Drafts");
        std::fs::create_dir_all(&deep).unwrap();
        for f in [
            deep.join("photo 1.png"),
            deep.join(".DS_Store"),
            base.join("Projects").join("top.txt"),
        ] {
            std::fs::write(f, b"x").unwrap();
        }
        let root = base.to_string_lossy().to_string();
        let cards = |folder: &str| -> Vec<(String, String, String)> {
            let mut cards: Vec<_> = super::scan_save_folder(&root, folder)
                .into_iter()
                .map(|f| {
                    (
                        f.name.to_string(),
                        f.label.to_string(),
                        f.file_type.to_string(),
                    )
                })
                .collect();
            cards.sort();
            cards
        };
        let card = |name: &str, label: &str, kind: &str| {
            (name.to_string(), label.to_string(), kind.to_string())
        };

        assert_eq!(cards(""), vec![card("Projects", "Projects", "folder")]);
        assert_eq!(
            cards("Projects"),
            vec![
                card("2025 Drafts", "2025 Drafts", "folder"),
                card("Projects/top.txt", "top.txt", "text")
            ]
        );
        assert_eq!(
            cards("Projects/2025 Drafts"),
            vec![card(
                "Projects/2025 Drafts/photo 1.png",
                "photo 1.png",
                "image"
            )]
        );
        std::fs::remove_dir_all(&base).unwrap();
    }
}

#[cfg(test)]
mod tests {
    use super::event_ends_the_session;

    #[test]
    fn a_health_timeout_does_not_end_the_session() {
        // The engine is already reconnecting when it reports this.
        assert!(!event_ends_the_session("reconnecting:health_timeout"));
        assert!(!event_ends_the_session("peer_disconnected:health_timeout"));
    }

    #[test]
    fn a_real_disconnect_ends_the_session() {
        assert!(event_ends_the_session("peer_disconnected:"));
        assert!(event_ends_the_session("gave_up:"));
        assert!(event_ends_the_session("gave_up:10_attempts"));
    }

    #[test]
    fn a_saved_identity_that_does_not_open_says_that_it_is_still_there() {
        for (cause, says) in [
            (
                "load identity: identity /x/identity.enc: identity: passphrase required",
                "protected with a passphrase",
            ),
            (
                "load identity: identity keychain: read master key: denied",
                "Press Retry and allow it",
            ),
            (
                "load address book: contacts /x/contacts.enc: decrypt",
                "nothing was replaced",
            ),
        ] {
            let text = super::engine_start_message(&format!("identity_unusable:{cause}"));
            assert!(text.contains(says), "{text}");
            assert!(!text.contains("identity_unusable"), "{text}");
        }
    }

    #[test]
    fn a_damaged_settings_file_says_which_line() {
        let text = super::engine_start_message(
            "settings_unreadable:parse /x/config.toml: toml: line 3: invalid escape character",
        );
        assert!(
            text.contains("settings file") && text.contains("line 3"),
            "{text}"
        );
    }

    #[test]
    fn a_setting_is_read_from_the_engines_lines() {
        let lines = "relay=https://r.example/?a=b\nno_fuse=true\nauto_connect_peer=\nlocal=false";
        assert_eq!(super::value_in(lines, "relay"), "https://r.example/?a=b");
        assert_eq!(super::value_in(lines, "no_fuse"), "true");
        assert_eq!(super::value_in(lines, "auto_connect_peer"), "");
        assert_eq!(
            super::value_in(lines, "stun"),
            "",
            "a value the engine does not name"
        );
    }

    #[test]
    fn the_end_of_a_session_says_where_the_files_are() {
        assert!(super::session_ended_text(true, true).contains("stay in Teleport"));
        assert!(super::session_ended_text(false, true).contains("stay in Teleport"));
        for friend_left in [true, false] {
            assert!(!super::session_ended_text(friend_left, false).contains("Teleport"));
        }
    }

    #[test]
    fn a_too_old_friend_shows_the_sentence_alone() {
        let raw = "create-room: Your friend's KeibiDrop is older than 0.5.0; ask them to update.";
        assert_eq!(
            super::humanize_error(raw),
            "Your friend's KeibiDrop is older than 0.5.0; ask them to update."
        );
    }

    #[test]
    fn a_busy_session_says_to_disconnect_first() {
        let s = "You are connected to another friend. Disconnect first.";
        assert_eq!(super::humanize_error(&format!("accept: {s}")), s);
    }

    #[test]
    fn an_invite_that_asks_for_an_own_device_says_it_is_saved_as_a_friend() {
        let mut offer = super::InviteOffer {
            safety_words: "amber bird cello dune".into(),
            ..Default::default()
        };
        // No name: the words stand for it, and are said once.
        assert_eq!(
            super::invite_hint(&offer),
            "Found a friend with the safety words amber bird cello dune."
        );
        offer.name = "Ana".into();
        assert_eq!(
            super::invite_hint(&offer),
            "Found Ana. Safety words: amber bird cello dune."
        );
        offer.trust = "mine".into();
        assert!(super::invite_hint(&offer).ends_with(" saved as a friend."));
    }

    #[test]
    fn a_code_says_the_time_it_ends_and_a_link_the_day() {
        let mut inv = super::Invite {
            form: "code".into(),
            code: "K7Q2-M4XP".into(),
            invite_link: "https://x/#i=a".into(),
            expires_at: "2027-01-05T22:31:01.5+01:00".into(),
            ..Default::default()
        };
        assert_eq!((inv.text(), inv.until().as_str()), ("K7Q2-M4XP", "22:31"));
        inv.form = "link".into();
        assert_eq!(
            (inv.text(), inv.until().as_str()),
            ("https://x/#i=a", "2027-01-05 22:31")
        );
    }

    #[test]
    fn a_busy_relay_is_said_once_and_plainly() {
        for s in [
            "The relay is busy right now. Try again in a minute.", // common.ErrServerAtCapacity
            "The relay got too many requests from this network. Try again in a minute.", // common.ErrRateLimitHit
        ] {
            assert_eq!(super::humanize_error(&format!("create-room: {s}")), s);
        }
    }

    #[test]
    fn the_engines_own_sentences_pass_as_they_are() {
        let s = "This invite has expired. Ask your friend for a new link.";
        assert_eq!(super::humanize_error(s), s);
    }

    #[test]
    fn a_device_that_leaves_mid_pairing_reads_plainly() {
        let left = "The other device left before the pairing finished. Try again.";
        assert_eq!(
            super::humanize_error("join-room: The other device ended the pairing. (EOF)"),
            left
        );
        assert_eq!(
            super::humanize_error(
                "join-room: failed to read peer key exchange: read tcp 192.168.0.35:62470->192.168.0.89:26493: wsarecv: An existing connection was forcibly closed by the remote host."
            ),
            left
        );
    }

    #[test]
    fn a_busy_device_reads_as_its_own_sentence() {
        let busy = "The other device is connecting with someone else. Try again in a moment.";
        assert_eq!(super::humanize_error(&format!("join-room: {busy}")), busy);
        assert_eq!(
            super::humanize_error(&format!(
                "join-room: failed to read peer key exchange: {busy}"
            )),
            busy
        );
    }

    #[test]
    fn a_friend_in_another_session_reads_plainly() {
        assert_eq!(
            super::humanize_error("the friend is connected with someone else"),
            "Your friend is connected with someone else. Try again later."
        );
    }

    #[test]
    fn a_connected_friend_is_named_with_the_name_in_the_contacts() {
        let friend = |name: &str, label: &str| super::Friend {
            name: name.into(),
            label: label.into(),
        };
        let kai = "Connected to Kai's laptop (in your contacts).";
        assert_eq!(friend("Kai's laptop", "Kai's laptop").connected(), kai);
        assert_eq!(friend("", "Kai's laptop").connected(), kai);
        assert_eq!(
            friend("Kai's laptop", "kai").connected(),
            "Connected to Kai's laptop (kai in your contacts)."
        );
    }

    #[test]
    fn local_mode_errors_name_the_local_next_step() {
        let refused = "join-room: dial tcp 192.168.0.9:26431: connectex: No connection could be made because the target machine actively refused it.";
        let timeout = "join-room: dial tcp 192.168.0.9:26431: i/o timeout";
        let r = super::humanize_error_in(refused, true);
        assert!(
            !r.contains("Local mode"),
            "in Local mode it does not send people to Local mode: {r}"
        );
        assert!(r.contains("same network"), "{r}");
        let t = super::humanize_error_in(timeout, true);
        assert!(
            !t.contains("pressed Connect"),
            "Local mode has no Connect to press: {t}"
        );
        // Outside Local mode the sentences stay as they were.
        assert_eq!(
            super::humanize_error_in(refused, false),
            "Can't reach your friend. Check your internet connection or try Local mode."
        );
        assert_eq!(
            super::humanize_error_in(timeout, false),
            "Your friend didn't respond in time. Check that they pressed Connect."
        );
    }

    // A send that fails after KD_Send returned (the engine's send_failed
    // event) is said in words, with the reason the engine gave.
    #[test]
    fn a_failed_send_says_the_files_were_not_sent_and_why() {
        assert_eq!(
            super::send_failed_message("connect cancelled", false),
            "The files were not sent: Connection cancelled."
        );
        let t =
            super::send_failed_message("join-room: dial tcp 192.168.0.9:26431: i/o timeout", false);
        assert!(
            t.starts_with("The files were not sent: Your friend didn't respond in time."),
            "{t}"
        );
    }

    // A friend who did not take the send in time is named, as the engine
    // words it (send.go noAnswerError), with nothing added.
    #[test]
    fn a_send_nobody_answered_names_the_friend() {
        assert_eq!(
            super::send_failed_message("Bob did not answer.", false),
            "The files were not sent: Bob did not answer."
        );
    }

    // An idle desktop in Local mode answers a device that taps it, as kd and
    // the mobile app do; before, it parked the tap and two desktops could not
    // pair by typed address at all.
    #[test]
    fn an_idle_window_in_local_mode_waits_for_a_tap() {
        assert!(super::should_listen_lan("idle", 0, 0, true));
    }

    #[test]
    fn no_listen_outside_local_mode_or_while_anything_else_runs() {
        assert!(
            !super::should_listen_lan("idle", 0, 0, false),
            "Local mode off"
        );
        for state in [
            "waiting_for_peer",
            "connected",
            "reconnecting",
            "gave_up",
            "mount_gone",
            "mount_failed",
            "",
        ] {
            assert!(
                !super::should_listen_lan(state, 0, 0, true),
                "engine state {state}"
            );
        }
        for action in [1, 2, 3] {
            assert!(
                !super::should_listen_lan("idle", 0, action, true),
                "room_action {action}: this window connects"
            );
        }
        assert!(
            !super::should_listen_lan("idle", 1, 0, true),
            "not on the connect screen"
        );
    }

    #[test]
    fn a_toast_stays_long_enough_to_read() {
        let short = super::toast_duration("Declined.");
        let info = super::toast_duration("Copied to clipboard");
        let error = super::toast_duration(
            "Can't reach your friend. Check that KeibiDrop is open on their device and that you are on the same network.",
        );
        assert!(short >= std::time::Duration::from_secs(2), "{short:?}");
        assert!(
            info < std::time::Duration::from_secs(3),
            "a short line stays brief: {info:?}"
        );
        assert!(
            error >= std::time::Duration::from_secs(6),
            "a long error stays to be read: {error:?}"
        );
        assert_eq!(
            super::toast_duration(&"x".repeat(500)),
            std::time::Duration::from_secs(8),
            "at most 8 s"
        );
    }

    #[test]
    fn a_click_copies_the_toast_text_but_not_its_own_confirmation() {
        assert_eq!(
            super::toast_copy_text(" Could not save the setting. ").as_deref(),
            Some("Could not save the setting.")
        );
        assert_eq!(
            super::toast_copy_text(super::TOAST_COPIED),
            None,
            "nothing to copy in the confirmation"
        );
        assert_eq!(super::toast_copy_text(""), None);
    }

    #[test]
    fn windows_wordings_read_like_the_others() {
        assert_eq!(
            super::humanize_error(
                "join-room: dial tcp 127.0.0.1:26998: connectex: No connection could be made because the target machine actively refused it."
            ),
            super::humanize_error("join-room: dial tcp 127.0.0.1:26998: connect: connection refused")
        );
        assert_eq!(
            super::humanize_error(
                "join-room: dial tcp 10.0.0.9:26431: connectex: A connection attempt failed because the connected party did not properly respond after a period of time, or established connection failed because connected host has failed to respond."
            ),
            super::humanize_error("join-room: dial tcp 10.0.0.9:26431: i/o timeout")
        );
    }

    #[test]
    fn an_unknown_error_gets_the_next_step() {
        assert_eq!(
            super::humanize_error("join-room: dial tcp: network is unreachable"),
            "dial tcp: network is unreachable. Try again. If it keeps happening, press Report problem."
        );
    }

    #[test]
    fn files_labels() {
        assert_eq!(super::files_label(1, 0), "1 file");
        assert_eq!(super::files_label(3, 2_100_000_000), "3 files (2.1 GB)");
        assert_eq!(super::files_label(2, 300_000), "2 files (300 kB)");
    }

    #[test]
    fn unrelated_events_are_left_alone() {
        for e in [
            "reconnecting:",
            "reconnected:",
            "resuming_downloads:3",
            "connection_mode:lan",
            "tokens_added",
            "",
        ] {
            assert!(!event_ends_the_session(e), "{e} ended the session");
        }
    }
}

#[cfg(test)]
mod connect_request_tests {
    use super::connect_request_body;

    #[test]
    fn the_request_shows_both_word_sets() {
        assert_eq!(
            connect_request_body("apple river stone cloud", "maple tiger lamp ocean"),
            "Their words: apple river stone cloud. Your words: maple tiger lamp ocean. Accept only if their screen shows your words."
        );
    }
}
