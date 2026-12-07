//! "Send with KeibiDrop" in the first level of the Windows 11 Explorer context
//! menu, through the app's sparse package. Invoke hands the files to the app as
//! the classic verb does (keibidrop.exe --send), which stays for Windows 10.

use std::path::{Path, PathBuf};

/// The text of the menu entry, the same as the classic verb.
pub const MENU_TITLE: &str = "Send with KeibiDrop";

/// The app that the entry starts, in the folder above this DLL.
pub const APP_EXE: &str = "keibidrop.exe";

/// The file name of this DLL in {app}\appx\.
pub const DLL_NAME: &str = "keibidrop_explorer_command.dll";

/// The COM class of the entry. The package manifest names the same class.
pub const CLSID_TEXT: &str = "DA26ED8F-28A7-48D1-B953-E95DB392A5C4";

/// The subject of the certificate that signs the release (Azure Artifact
/// Signing). The package publisher must be exactly this text, or Windows does
/// not accept the signed package.
pub const PUBLISHER: &str = "CN=KeibiSoft S.R.L., O=KeibiSoft S.R.L., L=Iasi, S=Iasi, C=RO";

/// The longest argument text one start gets, in UTF-16 units: 2048 characters
/// of ShellExecute parameters are safe. More files make more starts, which the
/// app joins into one Send dialog.
pub const ARGS_LIMIT: usize = 2_000;

// The shell attribute bits that GetState reads (shobjidl.h).
const SFGAO_FOLDER: u32 = 0x2000_0000;
const SFGAO_STREAM: u32 = 0x0040_0000;

/// The app next to this DLL: the DLL is in {app}\appx\, the app in {app}.
pub fn app_for_dll(dll: &Path) -> Option<PathBuf> {
    Some(dll.parent()?.parent()?.join(APP_EXE))
}

/// True for an item that Send does not take: a folder. Explorer also shows a
/// zip file as a folder, but it is a stream too, and Send takes it as a file.
pub fn is_folder(attributes: u32) -> bool {
    attributes & SFGAO_FOLDER != 0 && attributes & SFGAO_STREAM == 0
}

/// One argument in quotes, so the app's parser (the Microsoft C rules, as
/// std::env::args) reads back the same text: a backslash before a quote or the
/// closing quote is doubled.
pub fn quote_arg(arg: &str) -> String {
    let mut out = String::with_capacity(arg.len() + 2);
    out.push('"');
    let mut backslashes = 0;
    for c in arg.chars() {
        match c {
            '\\' => backslashes += 1,
            '"' => {
                out.extend(std::iter::repeat_n('\\', backslashes * 2 + 1));
                out.push('"');
                backslashes = 0;
            }
            _ => {
                out.extend(std::iter::repeat_n('\\', backslashes));
                out.push(c);
                backslashes = 0;
            }
        }
    }
    out.extend(std::iter::repeat_n('\\', backslashes * 2));
    out.push('"');
    out
}

/// The arguments of one start: --send, then each path in quotes.
pub fn send_args(paths: &[String]) -> String {
    let mut out = String::from("--send");
    for p in paths {
        out.push(' ');
        out.push_str(&quote_arg(p));
    }
    out
}

/// The UTF-16 units that one path adds to the arguments: a space and the
/// path in quotes.
pub fn arg_units(path: &String) -> usize {
    1 + quote_arg(path).encode_utf16().count()
}

/// Puts the items in groups, in order, so that each group's text (`fixed` units
/// plus `len` of each item) stays within `limit`. Each group is one start; an
/// item over the limit gets its own group.
pub fn batches<'a, T>(
    items: &'a [T],
    len: impl Fn(&T) -> usize,
    fixed: usize,
    limit: usize,
) -> Vec<&'a [T]> {
    let mut out = Vec::new();
    let mut start = 0;
    let mut used = fixed;
    for (i, item) in items.iter().enumerate() {
        let n = len(item);
        if i > start && used + n > limit {
            out.push(&items[start..i]);
            start = i;
            used = fixed;
        }
        used += n;
    }
    if start < items.len() {
        out.push(&items[start..]);
    }
    out
}

#[cfg(windows)]
pub mod com {
    //! The COM class and the two exports that Explorer's COM surrogate calls.

    use super::{app_for_dll, arg_units, batches, is_folder, send_args, ARGS_LIMIT, MENU_TITLE};
    use std::ffi::{c_void, OsString};
    use std::os::windows::ffi::OsStringExt;
    use std::path::{Path, PathBuf};
    use std::process::{Command, Stdio};
    use std::ptr::null_mut;
    use windows::Win32::Foundation::{
        CLASS_E_CLASSNOTAVAILABLE, CLASS_E_NOAGGREGATION, E_FAIL, E_NOTIMPL, E_POINTER, HMODULE,
        S_FALSE,
    };
    use windows::Win32::System::Com::{
        CoCreateInstance, CoTaskMemFree, IBindCtx, IClassFactory, IClassFactory_Impl, IDispatch,
        IServiceProvider, CLSCTX_LOCAL_SERVER,
    };
    use windows::Win32::System::LibraryLoader::{
        GetModuleFileNameW, GetModuleHandleExW, GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS,
        GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT,
    };
    use windows::Win32::System::SystemServices::{SFGAO_FLAGS, SFGAO_FOLDER, SFGAO_STREAM};
    use windows::Win32::System::Variant::VARIANT;
    use windows::Win32::UI::Shell::{
        IEnumExplorerCommand, IExplorerCommand, IExplorerCommand_Impl, IShellBrowser,
        IShellDispatch2, IShellFolderViewDual, IShellItemArray, IShellWindows, SHStrDupW,
        SID_STopLevelBrowser, ShellWindows, CSIDL_DESKTOP, ECF_DEFAULT, ECS_ENABLED, ECS_HIDDEN,
        SIGDN_FILESYSPATH, SVGIO_BACKGROUND, SWC_DESKTOP, SWFO_NEEDDISPATCH,
    };
    use windows_core::{
        implement, Interface, Ref, Result, BOOL, BSTR, GUID, HRESULT, HSTRING, PCWSTR, PWSTR,
    };

    /// The class ID of the entry (super::CLSID_TEXT).
    pub const CLSID_SEND: GUID = GUID::from_u128(0xDA26ED8F_28A7_48D1_B953_E95DB392A5C4);

    #[implement(IExplorerCommand)]
    struct SendCommand;

    impl IExplorerCommand_Impl for SendCommand_Impl {
        fn GetTitle(&self, _items: Ref<IShellItemArray>) -> Result<PWSTR> {
            unsafe { SHStrDupW(&HSTRING::from(MENU_TITLE)) }
        }

        // The app's own icon, as the classic verb shows it.
        fn GetIcon(&self, _items: Ref<IShellItemArray>) -> Result<PWSTR> {
            let mut icon = this_app().ok_or(E_NOTIMPL)?.into_os_string();
            icon.push(",0");
            unsafe { SHStrDupW(&HSTRING::from(icon.as_os_str())) }
        }

        fn GetToolTip(&self, _items: Ref<IShellItemArray>) -> Result<PWSTR> {
            Err(E_NOTIMPL.into())
        }

        fn GetCanonicalName(&self) -> Result<GUID> {
            Ok(CLSID_SEND)
        }

        // Send takes files: a selection with a folder in it does not show the
        // entry. The attributes come from the shell's cache, so this is fast.
        fn GetState(&self, items: Ref<IShellItemArray>, _ok_to_be_slow: BOOL) -> Result<u32> {
            let Some(items) = items.as_ref() else {
                return Ok(ECS_HIDDEN.0 as u32);
            };
            if has_folder(items)? {
                return Ok(ECS_HIDDEN.0 as u32);
            }
            Ok(ECS_ENABLED.0 as u32)
        }

        fn Invoke(&self, items: Ref<IShellItemArray>, _bind: Ref<IBindCtx>) -> Result<()> {
            let Some(items) = items.as_ref() else {
                return Ok(());
            };
            let paths = file_paths(items)?;
            if paths.is_empty() {
                return Ok(());
            }
            start_app(&paths)
        }

        fn GetFlags(&self) -> Result<u32> {
            Ok(ECF_DEFAULT.0 as u32)
        }

        fn EnumSubCommands(&self) -> Result<IEnumExplorerCommand> {
            Err(E_NOTIMPL.into())
        }
    }

    fn has_folder(items: &IShellItemArray) -> Result<bool> {
        for i in 0..unsafe { items.GetCount()? } {
            let item = unsafe { items.GetItemAt(i)? };
            let attributes =
                unsafe { item.GetAttributes(SFGAO_FLAGS(SFGAO_FOLDER.0 | SFGAO_STREAM.0))? };
            if is_folder(attributes.0) {
                return Ok(true);
            }
        }
        Ok(false)
    }

    /// The file system path of each selected item, in selection order. An
    /// item without one (a virtual item) is left out.
    fn file_paths(items: &IShellItemArray) -> Result<Vec<String>> {
        let mut paths = Vec::new();
        for i in 0..unsafe { items.GetCount()? } {
            let item = unsafe { items.GetItemAt(i)? };
            let Ok(name) = (unsafe { item.GetDisplayName(SIGDN_FILESYSPATH) }) else {
                continue;
            };
            let path = OsString::from_wide(unsafe { name.as_wide() });
            unsafe { CoTaskMemFree(Some(name.0 as *const c_void)) };
            paths.push(path.to_string_lossy().into_owned());
        }
        Ok(paths)
    }

    /// Starts "{app}\keibidrop.exe --send <paths>" once per group, through
    /// Explorer, so the app runs as from the Start menu. From this DLL's COM
    /// surrogate it would carry the package identity.
    fn start_app(paths: &[String]) -> Result<()> {
        let app = this_app().ok_or(E_FAIL)?;
        for group in batches(paths, arg_units, "--send".len(), ARGS_LIMIT) {
            if shell_execute(&app, &send_args(group)).is_err() {
                // No shell to ask (Explorer is not running): start the app
                // here. It then has the package identity, but the files still
                // reach the Send dialog.
                Command::new(&app)
                    .arg("--send")
                    .args(group)
                    .stdin(Stdio::null())
                    .stdout(Stdio::null())
                    .stderr(Stdio::null())
                    .spawn()
                    .map_err(|_| E_FAIL)?;
            }
        }
        Ok(())
    }

    /// Asks Explorer to start a program: ShellExecute on the desktop's shell
    /// dispatch object. Explorer creates the process with no package identity.
    fn shell_execute(app: &Path, args: &str) -> Result<()> {
        unsafe {
            let windows: IShellWindows =
                CoCreateInstance(&ShellWindows, None, CLSCTX_LOCAL_SERVER)?;
            let desktop_location = VARIANT::from(CSIDL_DESKTOP as i32);
            let empty = VARIANT::default();
            let mut hwnd = 0i32;
            let desktop = windows.FindWindowSW(
                &desktop_location,
                &empty,
                SWC_DESKTOP,
                &mut hwnd,
                SWFO_NEEDDISPATCH,
            )?;
            let browser: IShellBrowser = desktop
                .cast::<IServiceProvider>()?
                .QueryService(&SID_STopLevelBrowser)?;
            let view = browser.QueryActiveShellView()?;
            let background: IDispatch = view.GetItemObject(SVGIO_BACKGROUND)?;
            let shell: IShellDispatch2 = background
                .cast::<IShellFolderViewDual>()?
                .Application()?
                .cast()?;
            shell.ShellExecute(
                &BSTR::from(app.to_string_lossy().as_ref()),
                &VARIANT::from(args),
                &empty,
                &VARIANT::from("open"),
                &VARIANT::from(1i32), // SW_SHOWNORMAL
            )
        }
    }

    /// The path of this DLL, from the address of one of its functions.
    fn this_dll() -> Option<PathBuf> {
        let mut module = HMODULE::default();
        let anchor = this_dll as *const ();
        unsafe {
            GetModuleHandleExW(
                GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS
                    | GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT,
                PCWSTR(anchor as *const u16),
                &mut module,
            )
        }
        .ok()?;
        let mut buf = vec![0u16; 32_768];
        let n = unsafe { GetModuleFileNameW(Some(module), &mut buf) } as usize;
        (n > 0 && n < buf.len()).then(|| PathBuf::from(OsString::from_wide(&buf[..n])))
    }

    fn this_app() -> Option<PathBuf> {
        app_for_dll(&this_dll()?)
    }

    #[implement(IClassFactory)]
    struct Factory;

    impl IClassFactory_Impl for Factory_Impl {
        fn CreateInstance(
            &self,
            outer: Ref<windows_core::IUnknown>,
            iid: *const GUID,
            object: *mut *mut c_void,
        ) -> Result<()> {
            if object.is_null() || iid.is_null() {
                return Err(E_POINTER.into());
            }
            unsafe { *object = null_mut() };
            if !outer.is_null() {
                return Err(CLASS_E_NOAGGREGATION.into());
            }
            let command: IExplorerCommand = SendCommand.into();
            unsafe { command.query(iid, object).ok() }
        }

        fn LockServer(&self, _lock: BOOL) -> Result<()> {
            Ok(())
        }
    }

    /// COM asks for the class factory of the entry's class.
    /// # Safety
    /// COM passes valid pointers, as the DllGetClassObject contract says.
    #[no_mangle]
    #[allow(non_snake_case)]
    pub unsafe extern "system" fn DllGetClassObject(
        clsid: *const GUID,
        iid: *const GUID,
        out: *mut *mut c_void,
    ) -> HRESULT {
        if out.is_null() || clsid.is_null() || iid.is_null() {
            return E_POINTER;
        }
        unsafe { *out = null_mut() };
        if unsafe { *clsid } != CLSID_SEND {
            return CLASS_E_CLASSNOTAVAILABLE;
        }
        let factory: IClassFactory = Factory.into();
        unsafe { factory.query(iid, out) }
    }

    /// The surrogate process ends when it is idle; the DLL stays loaded
    /// until then.
    #[no_mangle]
    #[allow(non_snake_case)]
    pub extern "system" fn DllCanUnloadNow() -> HRESULT {
        S_FALSE
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn paths(v: &[&str]) -> Vec<String> {
        v.iter().map(|s| s.to_string()).collect()
    }

    // Many small paths go in one start. Long ones split, so no start's
    // arguments go over the limit, and no path is lost or put out of order.
    #[test]
    fn paths_split_into_starts_under_the_arguments_limit() {
        let few = paths(&["C:\\a.txt", "C:\\my files\\b c.txt"]);
        assert_eq!(batches(&few, arg_units, 6, ARGS_LIMIT), vec![&few[..]]);

        let long: Vec<String> = (0..50)
            .map(|i| format!("C:\\{}\\{i}.bin", "d".repeat(200)))
            .collect();
        let groups = batches(&long, arg_units, 6, ARGS_LIMIT);
        assert!(
            groups.len() > 1,
            "50 paths of 200 characters do not fit in one start"
        );
        for g in &groups {
            assert!(send_args(g).encode_utf16().count() <= ARGS_LIMIT);
        }
        assert_eq!(groups.concat(), long);

        let huge = format!("C:\\{}", "x".repeat(ARGS_LIMIT));
        let mixed = vec!["C:\\a.txt".to_string(), huge, "C:\\b.txt".to_string()];
        assert_eq!(
            batches(&mixed, arg_units, 6, ARGS_LIMIT).len(),
            3,
            "a path over the limit alone gets its own start"
        );
        assert!(batches::<String>(&[], arg_units, 6, ARGS_LIMIT).is_empty());
    }

    // Spaces stay inside the quotes; a backslash before the closing quote is
    // doubled; a quote in the text is escaped.
    #[test]
    fn arguments_are_quoted_the_way_the_app_reads_them() {
        assert_eq!(
            quote_arg("C:\\my files\\b c.txt"),
            "\"C:\\my files\\b c.txt\""
        );
        assert_eq!(quote_arg("C:\\dir\\"), "\"C:\\dir\\\\\"");
        assert_eq!(quote_arg("a\"b"), "\"a\\\"b\"");
        assert_eq!(
            send_args(&paths(&["C:\\a.txt", "C:\\b c.txt"])),
            "--send \"C:\\a.txt\" \"C:\\b c.txt\""
        );
    }

    // A folder in the selection hides the entry; a zip file does not.
    #[test]
    fn folders_hide_the_entry_and_zip_files_do_not() {
        assert!(is_folder(SFGAO_FOLDER));
        assert!(!is_folder(SFGAO_FOLDER | SFGAO_STREAM), "a zip file");
        assert!(!is_folder(0), "a plain file");
    }

    #[cfg(windows)]
    #[test]
    fn the_app_is_in_the_folder_above_the_appx_folder() {
        assert_eq!(
            app_for_dll(Path::new(
                r"C:\Program Files\KeibiDrop\appx\keibidrop_explorer_command.dll"
            )),
            Some(PathBuf::from(r"C:\Program Files\KeibiDrop\keibidrop.exe"))
        );
        assert_eq!(
            app_for_dll(Path::new("keibidrop_explorer_command.dll")),
            None
        );
    }

    // Windows' own parser (CommandLineToArgvW) reads the arguments back as
    // the same paths: spaces, diacritics, a trailing backslash.
    #[cfg(windows)]
    #[test]
    fn windows_reads_the_arguments_back_as_the_same_paths() {
        use windows::Win32::Foundation::{LocalFree, HLOCAL};
        use windows::Win32::UI::Shell::CommandLineToArgvW;
        use windows_core::HSTRING;
        let sent = paths(&[
            "C:\\a.txt",
            "C:\\my files\\photo one.jpg",
            "C:\\x\\\u{103}\u{ee}\u{219} note.txt",
            "C:\\dir\\",
        ]);
        let line = format!("app.exe {}", send_args(&sent));
        let mut argc = 0i32;
        let argv = unsafe { CommandLineToArgvW(&HSTRING::from(line.as_str()), &mut argc) };
        assert!(!argv.is_null());
        let got: Vec<String> = (0..argc as usize)
            .map(|i| unsafe { (*argv.add(i)).to_string().unwrap() })
            .collect();
        unsafe { LocalFree(Some(HLOCAL(argv as _))) };
        let mut want = vec!["app.exe".to_string(), "--send".to_string()];
        want.extend(sent);
        assert_eq!(got, want);
    }

    // The class ID in code and in the manifest text are the same, and the
    // attribute bits are the ones the Windows headers have.
    #[cfg(windows)]
    #[test]
    fn the_class_id_and_the_attribute_bits_match_windows() {
        assert_eq!(format!("{:?}", com::CLSID_SEND), CLSID_TEXT);
        assert_eq!(
            windows::Win32::System::SystemServices::SFGAO_FOLDER.0,
            SFGAO_FOLDER
        );
        assert_eq!(
            windows::Win32::System::SystemServices::SFGAO_STREAM.0,
            SFGAO_STREAM
        );
    }

    // The package manifest names this DLL's class for every file type (not
    // for folders), the app as the executable, external content, and the
    // publisher of the release certificate.
    #[test]
    fn the_package_manifest_names_this_class_and_the_release_publisher() {
        let path = Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../installer/windows/appx/AppxManifest.xml");
        let m = std::fs::read_to_string(&path).expect("installer/windows/appx/AppxManifest.xml");
        for needle in [
            format!("Publisher=\"{PUBLISHER}\""),
            format!("<desktop5:Verb Id=\"SendWithKeibiDrop\" Clsid=\"{CLSID_TEXT}\""),
            format!("<com:Class Id=\"{CLSID_TEXT}\" Path=\"appx\\{DLL_NAME}\""),
            format!("Executable=\"{APP_EXE}\""),
            "<desktop5:ItemType Type=\"*\">".to_string(),
            "<uap10:AllowExternalContent>true</uap10:AllowExternalContent>".to_string(),
        ] {
            assert!(m.contains(&needle), "the manifest lacks {needle}");
        }
        assert!(
            !m.contains("Type=\"Directory\""),
            "Send takes files: no entry for folders"
        );
    }
}
