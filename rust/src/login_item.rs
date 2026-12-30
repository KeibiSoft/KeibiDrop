//! "Start at login", off by default. The entry the OS keeps is the state: a
//! LaunchAgent plist on macOS, the Run key on Windows, an XDG autostart entry
//! on Linux, each starting the app with --hidden.

use std::path::PathBuf;

#[cfg(target_os = "macos")]
const LABEL: &str = "com.keibisoft.keibidrop";

pub fn is_on() -> bool {
    #[cfg(target_os = "windows")]
    {
        reg(&["query", RUN_KEY, "/v", "KeibiDrop"])
    }
    #[cfg(not(target_os = "windows"))]
    {
        entry_path().map(|p| p.exists()).unwrap_or(false)
    }
}

/// Writes or removes the entry. The error is one sentence for a toast.
pub fn set(on: bool) -> Result<(), String> {
    let exe = std::env::current_exe().map_err(|e| format!("cannot find the app: {e}"))?;
    let exe = exe.to_string_lossy().to_string();
    #[cfg(target_os = "windows")]
    {
        let ok = if on {
            reg(&[
                "add",
                RUN_KEY,
                "/v",
                "KeibiDrop",
                "/t",
                "REG_SZ",
                "/d",
                &format!("\"{exe}\" --hidden"),
                "/f",
            ])
        } else {
            reg(&["delete", RUN_KEY, "/v", "KeibiDrop", "/f"])
        };
        return if ok {
            Ok(())
        } else {
            Err("the registry refused the change".into())
        };
    }
    #[cfg(not(target_os = "windows"))]
    {
        let path = entry_path().ok_or("no home folder")?;
        if !on {
            return match std::fs::remove_file(&path) {
                Ok(()) => Ok(()),
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(()),
                Err(e) => Err(e.to_string()),
            };
        }
        if let Some(dir) = path.parent() {
            std::fs::create_dir_all(dir).map_err(|e| e.to_string())?;
        }
        std::fs::write(&path, entry_text(&exe)).map_err(|e| e.to_string())
    }
}

#[cfg(target_os = "windows")]
const RUN_KEY: &str = r"HKCU\Software\Microsoft\Windows\CurrentVersion\Run";

// reg.exe ships with Windows; no window flashes for it.
#[cfg(target_os = "windows")]
fn reg(args: &[&str]) -> bool {
    use std::os::windows::process::CommandExt;
    const CREATE_NO_WINDOW: u32 = 0x0800_0000;
    std::process::Command::new("reg")
        .args(args)
        .creation_flags(CREATE_NO_WINDOW)
        .output()
        .map(|o| o.status.success())
        .unwrap_or(false)
}

#[cfg(target_os = "macos")]
fn entry_path() -> Option<PathBuf> {
    let home = std::env::var_os("HOME")?;
    Some(
        PathBuf::from(home)
            .join("Library/LaunchAgents")
            .join(format!("{LABEL}.plist")),
    )
}

#[cfg(target_os = "macos")]
fn entry_text(exe: &str) -> String {
    let exe = exe
        .replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;");
    format!(
        "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n\
         <!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n\
         <plist version=\"1.0\">\n<dict>\n\
         \t<key>Label</key>\n\t<string>{LABEL}</string>\n\
         \t<key>ProgramArguments</key>\n\t<array>\n\t\t<string>{exe}</string>\n\t\t<string>--hidden</string>\n\t</array>\n\
         \t<key>RunAtLoad</key>\n\t<true/>\n\
         </dict>\n</plist>\n"
    )
}

#[cfg(all(unix, not(target_os = "macos")))]
fn entry_path() -> Option<PathBuf> {
    let base = match std::env::var_os("XDG_CONFIG_HOME") {
        Some(dir) if !dir.is_empty() => PathBuf::from(dir),
        _ => PathBuf::from(std::env::var_os("HOME")?).join(".config"),
    };
    Some(base.join("autostart/keibidrop.desktop"))
}

#[cfg(all(unix, not(target_os = "macos")))]
fn entry_text(exe: &str) -> String {
    format!(
        "[Desktop Entry]\nType=Application\nName=KeibiDrop\nExec=\"{}\" --hidden\nTerminal=false\nX-GNOME-Autostart-enabled=true\n",
        exe.replace('"', "\\\"")
    )
}

#[cfg(target_os = "windows")]
#[allow(dead_code)]
fn entry_path() -> Option<PathBuf> {
    None
}
