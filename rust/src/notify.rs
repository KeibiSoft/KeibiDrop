//! System notifications, plain or with Accept and Decline; a button calls
//! `answer` with what it answers, as the in-app card does. Every call runs off
//! the UI thread and fails silently: the notifier is a courtesy, never a
//! dependency.

use keibidrop_rust::answer::Answer;
use std::sync::OnceLock;

type OnAnswer = Box<dyn Fn(Answer, bool) + Send + Sync>;

static ANSWER: OnceLock<OnAnswer> = OnceLock::new();
// A tap on the notification itself, not on a button: show the window.
static OPEN: OnceLock<Box<dyn Fn() + Send + Sync>> = OnceLock::new();

/// Keeps the two callbacks and, on macOS, sets the notification center up
/// (delegate, the Accept/Decline category, the permission request).
pub fn init(
    answer: impl Fn(Answer, bool) + Send + Sync + 'static,
    open: impl Fn() + Send + Sync + 'static,
) {
    let _ = ANSWER.set(Box::new(answer));
    let _ = OPEN.set(Box::new(open));
    #[cfg(target_os = "macos")]
    mac::init();
}

fn answer(what: &Answer, accept: bool) {
    if let Some(f) = ANSWER.get() {
        f(what.clone(), accept);
    }
}

fn open_window() {
    if let Some(f) = OPEN.get() {
        f();
    }
}

/// A notification that only informs.
pub fn plain(body: &str) {
    let body = body.to_string();
    std::thread::spawn(move || {
        let _ = std::panic::catch_unwind(|| {
            #[cfg(target_os = "macos")]
            {
                if mac::ready() {
                    mac::post(&mac::fresh_id(), "KeibiDrop", &body, None);
                } else {
                    mac::osascript(&body);
                }
            }
            #[cfg(not(target_os = "macos"))]
            {
                let _ = notify_rust::Notification::new()
                    .summary("KeibiDrop")
                    .body(&body)
                    .timeout(notify_rust::Timeout::Milliseconds(4000))
                    .show();
            }
        });
    });
}

/// A notification with Accept and Decline for `what`. Kind and key are its
/// identity: a second one for the same request replaces the first.
pub fn ask(what: &Answer, title: &str, body: &str) {
    let (what, title, body) = (what.clone(), title.to_string(), body.to_string());
    std::thread::spawn(move || {
        let _ = std::panic::catch_unwind(|| {
            #[cfg(target_os = "macos")]
            {
                if mac::ready() {
                    let (kind, key) = what.parts();
                    mac::post(&format!("{kind}-{key}"), &title, &body, Some(&what));
                } else {
                    // No buttons here: the window is the place to answer.
                    mac::osascript(&format!("{title}. {body}"));
                }
            }
            #[cfg(target_os = "windows")]
            win::ask(&what, &title, &body);
            #[cfg(all(unix, not(target_os = "macos")))]
            linux::ask(&what, &title, &body);
        });
    });
}

#[cfg(target_os = "macos")]
mod mac {
    use super::{answer, open_window};
    use block2::RcBlock;
    use keibidrop_rust::answer::Answer;
    use objc2::rc::Retained;
    use objc2::runtime::{AnyObject, Bool, NSObject, NSObjectProtocol, ProtocolObject};
    use objc2::{define_class, msg_send, AnyThread};
    use objc2_foundation::{NSArray, NSBundle, NSDictionary, NSError, NSSet, NSString};
    use objc2_user_notifications::{
        UNAuthorizationOptions, UNMutableNotificationContent, UNNotification, UNNotificationAction,
        UNNotificationActionOptions, UNNotificationCategory, UNNotificationCategoryOptions,
        UNNotificationPresentationOptions, UNNotificationRequest, UNNotificationResponse,
        UNNotificationSettings, UNNotificationSound, UNUserNotificationCenter,
        UNUserNotificationCenterDelegate,
    };
    use std::process::Command;
    use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};

    static READY: AtomicBool = AtomicBool::new(false);
    static SERIAL: AtomicU64 = AtomicU64::new(0);
    const CATEGORY: &str = "KD_ASK";
    const KEY_KIND: &str = "kind";
    const KEY_KEY: &str = "key";
    const DEFAULT_ACTION: &str = "com.apple.UNNotificationDefaultActionIdentifier";

    define_class!(
        #[unsafe(super(NSObject))]
        #[name = "KeibiDropNotifyDelegate"]
        struct Delegate;

        unsafe impl NSObjectProtocol for Delegate {}

        unsafe impl UNUserNotificationCenterDelegate for Delegate {
            // Shown as a banner even while the app is in front.
            #[unsafe(method(userNotificationCenter:willPresentNotification:withCompletionHandler:))]
            fn will_present(
                &self,
                _center: &UNUserNotificationCenter,
                _notification: &UNNotification,
                done: &block2::DynBlock<dyn Fn(UNNotificationPresentationOptions)>,
            ) {
                done.call((UNNotificationPresentationOptions::Banner
                    | UNNotificationPresentationOptions::List
                    | UNNotificationPresentationOptions::Sound,));
            }

            #[unsafe(method(userNotificationCenter:didReceiveNotificationResponse:withCompletionHandler:))]
            fn did_receive(
                &self,
                _center: &UNUserNotificationCenter,
                response: &UNNotificationResponse,
                done: &block2::DynBlock<dyn Fn()>,
            ) {
                let action = response.actionIdentifier().to_string();
                let info = response.notification().request().content().userInfo();
                let text = |name: &str| {
                    let key: Retained<NSString> = NSString::from_str(name);
                    info.objectForKey(&key)
                        .and_then(|v| v.downcast::<NSString>().ok())
                        .map(|s| s.to_string())
                        .unwrap_or_default()
                };
                // A notification from an older build carries no kind: its
                // buttons do nothing, the window shows what waits.
                let what = Answer::from_parts(&text(KEY_KIND), &text(KEY_KEY));
                match (action.as_str(), what) {
                    ("accept", Some(w)) => answer(&w, true),
                    ("decline", Some(w)) => answer(&w, false),
                    (DEFAULT_ACTION, _) => open_window(),
                    _ => {}
                }
                done.call(());
            }
        }
    );

    /// Delegate, category and permission; a no-op outside a bundle.
    pub fn init() {
        if NSBundle::mainBundle().bundleIdentifier().is_none() {
            return;
        }
        let center = UNUserNotificationCenter::currentNotificationCenter();
        let delegate: Retained<Delegate> = unsafe { msg_send![Delegate::alloc(), init] };
        center.setDelegate(Some(ProtocolObject::from_ref(&*delegate)));
        // The center holds the delegate weakly; it lives as long as the app.
        std::mem::forget(delegate);

        let accept = UNNotificationAction::actionWithIdentifier_title_options(
            &NSString::from_str("accept"),
            &NSString::from_str("Accept"),
            UNNotificationActionOptions::empty(),
        );
        let decline = UNNotificationAction::actionWithIdentifier_title_options(
            &NSString::from_str("decline"),
            &NSString::from_str("Decline"),
            UNNotificationActionOptions::empty(),
        );
        let category =
            UNNotificationCategory::categoryWithIdentifier_actions_intentIdentifiers_options(
                &NSString::from_str(CATEGORY),
                &NSArray::from_retained_slice(&[accept, decline]),
                &NSArray::<NSString>::from_slice(&[]),
                UNNotificationCategoryOptions::empty(),
            );
        center.setNotificationCategories(&NSSet::from_retained_slice(&[category]));

        let done = RcBlock::new(|granted: Bool, error: *mut NSError| {
            if !granted.as_bool() {
                // The reason helps: a denial in System Settings, or a bundle
                // the center refuses (unsigned, outside an app folder).
                let why = unsafe { error.as_ref() }
                    .map(|e| e.localizedDescription().to_string())
                    .unwrap_or_else(|| "not allowed in System Settings".to_string());
                eprintln!("Notifications are off for KeibiDrop: {why}.");
            }
        });
        center.requestAuthorizationWithOptions_completionHandler(
            UNAuthorizationOptions::Alert | UNAuthorizationOptions::Sound,
            &done,
        );
        let settings = RcBlock::new(|s: core::ptr::NonNull<UNNotificationSettings>| {
            let status = unsafe { s.as_ref() }.authorizationStatus();
            println!("Notification permission status: {}.", status.0);
        });
        center.getNotificationSettingsWithCompletionHandler(&settings);
        READY.store(true, Ordering::Relaxed);
    }

    pub fn ready() -> bool {
        READY.load(Ordering::Relaxed)
    }

    pub fn fresh_id() -> String {
        format!("kd-{}", SERIAL.fetch_add(1, Ordering::Relaxed))
    }

    /// Posts one notification; with `what` it carries the Accept and Decline
    /// buttons and what they answer.
    pub fn post(id: &str, title: &str, body: &str, what: Option<&Answer>) {
        let content = UNMutableNotificationContent::new();
        content.setTitle(&NSString::from_str(title));
        content.setBody(&NSString::from_str(body));
        content.setSound(Some(&UNNotificationSound::defaultSound()));
        if let Some(what) = what {
            content.setCategoryIdentifier(&NSString::from_str(CATEGORY));
            let (kind, key) = what.parts();
            let names = [NSString::from_str(KEY_KIND), NSString::from_str(KEY_KEY)];
            let values = [NSString::from_str(kind), NSString::from_str(key)];
            let info: Retained<NSDictionary<NSString, NSString>> =
                NSDictionary::from_slices(&[&*names[0], &*names[1]], &[&*values[0], &*values[1]]);
            // The content takes an untyped dictionary.
            let info: Retained<NSDictionary<AnyObject, AnyObject>> =
                unsafe { Retained::cast_unchecked(info) };
            unsafe { content.setUserInfo(&info) };
        }
        let request = UNNotificationRequest::requestWithIdentifier_content_trigger(
            &NSString::from_str(id),
            &content,
            None,
        );
        // The center's answer is the only trace a dropped notification leaves.
        let posted = RcBlock::new(|error: *mut NSError| {
            if let Some(e) = unsafe { error.as_ref() } {
                eprintln!("Notification not shown: {}.", e.localizedDescription());
            }
        });
        UNUserNotificationCenter::currentNotificationCenter()
            .addNotificationRequest_withCompletionHandler(&request, Some(&posted));
    }

    /// The old route, for a bare binary: a banner with no buttons.
    pub fn osascript(body: &str) {
        let script = format!(
            "display notification \"{}\" with title \"KeibiDrop\"",
            body.replace('\\', "\\\\").replace('\"', "\\\"")
        );
        let _ = Command::new("osascript").arg("-e").arg(&script).output();
    }
}

#[cfg(target_os = "windows")]
mod win {
    use super::{answer, open_window};
    use keibidrop_rust::answer::Answer;
    use tauri_winrt_notification::Toast;

    // Windows drops a toast from an application id without a Start menu
    // shortcut. The installer's shortcuts carry KeibiSoft.KeibiDrop and leave a
    // marker file; the zip keeps the PowerShell id.
    pub fn toast_app_id() -> &'static str {
        if option_env!("KEIBIDROP_INSTALLER_BUILD").is_some() {
            return "KeibiSoft.KeibiDrop";
        }
        let marker = std::env::current_exe()
            .ok()
            .and_then(|exe| exe.parent().map(|d| d.join("installed-by-setup")))
            .map(|m| m.exists())
            .unwrap_or(false);
        if marker {
            "KeibiSoft.KeibiDrop"
        } else {
            Toast::POWERSHELL_APP_ID
        }
    }

    pub fn ask(what: &Answer, title: &str, body: &str) {
        let what = what.clone();
        let shown = Toast::new(toast_app_id())
            .title(title)
            .text1(body)
            .add_button("Accept", "accept")
            .add_button("Decline", "decline")
            .on_activated(move |action| {
                match action.as_deref() {
                    Some("accept") => answer(&what, true),
                    Some("decline") => answer(&what, false),
                    _ => open_window(),
                }
                Ok(())
            })
            .show();
        if let Err(e) = shown {
            eprintln!("Notification not shown: {e}");
        }
    }
}

#[cfg(all(unix, not(target_os = "macos")))]
mod linux {
    use super::{answer, open_window};
    use keibidrop_rust::answer::Answer;

    // The notification server's actions; a server without them shows the
    // text alone, and the window is the place to answer.
    pub fn ask(what: &Answer, title: &str, body: &str) {
        let handle = notify_rust::Notification::new()
            .summary(title)
            .body(body)
            .action("accept", "Accept")
            .action("decline", "Decline")
            .action("default", "Open")
            .timeout(notify_rust::Timeout::Never)
            .show();
        let Ok(handle) = handle else { return };
        handle.wait_for_action(|a| match a {
            "accept" => answer(what, true),
            "decline" => answer(what, false),
            "default" => open_window(),
            _ => {}
        });
    }
}
