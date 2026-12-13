// Platform-specific bindgen helpers — one per OS, mirroring Go's _windows.go convention.
#[cfg(target_os = "linux")]
include!("build_platform_linux.rs");
#[cfg(target_os = "windows")]
include!("build_platform_windows.rs");
#[cfg(not(any(target_os = "linux", target_os = "windows")))]
include!("build_platform_other.rs");

/// The version `make ... VERSION=x.y.z` exports, without a leading "v", with
/// its numeric part packed for the version resource (a.b.c.d, 16 bits each).
/// None without a version that starts with digits.
#[cfg(target_os = "windows")]
fn release_version() -> Option<(String, u64)> {
    let raw = std::env::var("VERSION").ok()?;
    let text = raw.trim().trim_start_matches('v').to_string();
    let numeric: Vec<u64> = text
        .split(|c: char| !c.is_ascii_digit() && c != '.')
        .next()?
        .split('.')
        .filter_map(|p| p.parse().ok())
        .collect();
    if numeric.is_empty() {
        return None;
    }
    let part = |i: usize| numeric.get(i).copied().unwrap_or(0) & 0xffff;
    let packed = (part(0) << 48) | (part(1) << 32) | (part(2) << 16) | part(3);
    Some((text, packed))
}

fn main() {
    // Debug builds emit slint element info so the headless UI tests
    // (tests/ui.rs) can query elements. Release output is unchanged.
    let debug = std::env::var("DEBUG").as_deref() == Ok("true");
    // The dark Fluent style on every OS: the UI is dark whatever the system
    // color scheme, so the std widgets (scroll bars, text editors) are too.
    let config = slint_build::CompilerConfiguration::new()
        .with_debug_info(debug)
        .with_style("fluent-dark".into());
    slint_build::compile_with_config("src/ui.slint", config).unwrap();

    // The Windows version resource: the icon, FileDescription and the version,
    // which the installer, the Restart Manager and Properties show. The version
    // is the release's (make VERSION=...), else the crate's.
    #[cfg(target_os = "windows")]
    {
        println!("cargo:rerun-if-env-changed=VERSION");
        let mut res = winresource::WindowsResource::new();
        res.set_icon("assets/keibidrop.ico");
        res.set("FileDescription", "KeibiDrop");
        res.set("ProductName", "KeibiDrop");
        res.set("CompanyName", "KeibiSoft SRL");
        res.set("LegalCopyright", "Copyright (C) 2024-2026 KeibiSoft SRL");
        res.set("OriginalFilename", "keibidrop.exe");
        res.set("InternalName", "keibidrop");
        if let Some((text, packed)) = release_version() {
            res.set("FileVersion", &text);
            res.set("ProductVersion", &text);
            res.set_version_info(winresource::VersionInfo::FILEVERSION, packed);
            res.set_version_info(winresource::VersionInfo::PRODUCTVERSION, packed);
        }
        res.compile().expect("Failed to compile Windows resources");
    }

    // Tell cargo to look for shared libraries in the project root
    println!("cargo:rustc-link-search=native=..");
    println!("cargo:rustc-link-lib=static=keibidrop");
    println!("cargo:rustc-link-lib=static=keibidrop");
    if std::env::var("CARGO_CFG_TARGET_OS").as_deref() == Ok("macos") {
        println!("cargo:rustc-link-lib=framework=CoreFoundation");
        println!("cargo:rustc-link-lib=framework=Security");
        // The engine's QUIC lane on macOS uses Network.framework.
        println!("cargo:rustc-link-lib=framework=Network");
        println!("cargo:rustc-link-lib=resolv");
    }
    // Re-run if the header changes
    println!("cargo:rerun-if-changed=../libkeibidrop.h");

    // Use bindgen to generate bindings
    let builder = bindgen::Builder::default()
        .header("../libkeibidrop.h")
        .raw_line("#![allow(non_upper_case_globals)]")
        .raw_line("#![allow(non_camel_case_types)]")
        .raw_line("#![allow(non_snake_case)]")
        .raw_line("#![allow(dead_code)]");

    let builder = configure_bindgen_for_platform(builder);

    let bindings = builder.generate().expect("Unable to generate bindings");

    bindings
        .write_to_file("src/bindings.rs")
        .expect("Couldn't write bindings!");
}
