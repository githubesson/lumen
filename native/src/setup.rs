//! Run the installer in the extracted client, before the single-instance lock,
//! network, media session or player starts. NSIS owns the silent install work.
use std::os::windows::process::CommandExt;
use std::path::PathBuf;
use std::process::{Child, Command};
use std::time::Duration;

use crate::theme::{Mode, Theme};
use crate::ui::{Btn, brand_mark_with_shadow, font, ico, iconbtn, icons as i, kit, line};
use rune::{AppSpec, Cx, El, Tx, col, el, row, text};

mod corners;

fn theme() -> Theme {
    Theme::new(Mode::Dark, 10, Default::default(), Default::default())
}

const SIZE: (f32, f32) = (520., 448.);
const FOLDER: &str = "Lumen Native";

struct Setup {
    package: PathBuf,
    folder: PathBuf,
    shortcut: bool,
    worker: Option<Child>,
    installed: bool,
    error: Option<&'static str>,
}

fn init() -> Setup {
    let mut args = std::env::args_os().skip(2);
    Setup {
        package: args.next().expect("setup executable").into(),
        folder: args.next().expect("install location").into(),
        shortcut: true,
        worker: None,
        installed: false,
        error: None,
    }
}

pub fn run() {
    if std::env::args_os().nth(3).is_none() {
        return;
    }
    let spec = AppSpec {
        fonts: crate::FONTS,
        families: ("Geist", "Geist Mono"),
        poll: Some(poll),
        on_key: Some(|s, key, tx| {
            if key.key == rune::Key::Escape && s.worker.is_none() {
                tx.quit();
                return true;
            }
            false
        }),
        ..AppSpec::new("Lumen Setup", SIZE, init, view)
    };
    rune::App::new(spec)
        .args(std::env::args().skip(4))
        .window_options(rune::WindowOptions {
            // A solid surface also works without DirectComposition.
            transparent: false,
            borderless: true,
            resizable: false,
            min_size: Some(SIZE),
            max_size: Some(SIZE),
            ..Default::default()
        })
        .on_window(corners::install)
        .run();
}

fn choose(_: &mut Setup, tx: &mut Tx) {
    tx.open_folder(
        rune::FileDialogOptions {
            title: "Choose where to install Lumen".into(),
            ..Default::default()
        },
        |s: &mut Setup, result, _| match result {
            Ok(Some(mut folder)) => {
                if !folder.file_name().is_some_and(|name| name.eq_ignore_ascii_case(FOLDER)) {
                    folder.push(FOLDER);
                }
                s.folder = folder;
                s.error = None;
            }
            Err(_) => s.error = Some("Couldn’t open the folder picker. Try again."),
            _ => {}
        },
    );
}

fn install(s: &mut Setup, tx: &mut Tx) {
    if s.worker.is_some() {
        return;
    }
    // Leave room for the uninstaller name inside NSIS's path limit.
    if !s.folder.is_absolute() || s.folder.to_string_lossy().encode_utf16().count() > 235 {
        s.error = Some("Choose a shorter install location on this computer.");
        return;
    }
    let mut cmd = Command::new(&s.package);
    cmd.arg("/S");
    if !s.shortcut {
        cmd.arg("--no-desktop");
    }
    // NSIS requires /D to be the last argument, unquoted even with spaces.
    cmd.raw_arg(format!("/D={}", s.folder.display()));
    match cmd.spawn() {
        Ok(child) => {
            s.error = None;
            s.worker = Some(child);
            tx.instant();
            tx.wake_after(Duration::from_millis(100));
        }
        Err(_) => s.error = Some("Couldn’t start setup. Reopen the downloaded installer."),
    }
}

fn poll(s: &mut Setup, _: f64, tx: &mut Tx) -> bool {
    let Some(child) = &mut s.worker else { return false };
    match child.try_wait() {
        Ok(None) => {
            tx.wake_after(Duration::from_millis(100));
            return false;
        }
        Ok(Some(status)) if status.success() && s.folder.join("Lumen.exe").is_file() => s.installed = true,
        Ok(Some(status)) if status.code() == Some(10) => s.error = Some("Close Lumen, then try again."),
        _ => s.error = Some("Couldn’t install here. Check free space or choose another folder."),
    }
    tx.instant();
    s.worker = None;
    true
}

fn launch(s: &mut Setup, tx: &mut Tx) {
    match Command::new(s.folder.join("Lumen.exe")).current_dir(&s.folder).spawn() {
        Ok(_) => tx.quit(),
        Err(_) => s.error = Some("Couldn’t open Lumen. Try the Start menu."),
    }
}

fn quit(_: &mut Setup, tx: &mut Tx) {
    tx.quit();
}

// Taper the waveform into the mark and the two edges of the window.
fn waveform(busy: bool) -> El {
    let mut wave = row().w_full().h(80.).gap(3.).items_center().justify_center().inert();
    for n in -51i32..=51 {
        let x = n as f32;
        let envelope = ((x.abs() - 6.) / 45.).clamp(0., 1.);
        let amp = (envelope * std::f32::consts::PI).sin();
        let h = 2. + amp * (10. + 44. * (x * 0.21).sin().abs() * (x * 1.37).cos().abs());
        let mut bar = el().size(2., h).radius(1.).fill(rune::oklcha(0.72, 0.17, 295., amp * 0.68));
        if busy {
            bar = bar.looping(rune::LoopSpec::cycle(rune::Cycle {
                period: 1.2,
                phase: -x.abs() / 50.,
                stops: &[(0., 1.), (0.5, 0.22), (1., 1.)],
                still: 0.85,
                fps: 30.,
            }));
        }
        wave = wave.child(bar);
    }
    wave
}

fn view(s: &Setup, _: &mut Cx<Setup>) -> El {
    let t = &theme();
    let busy = s.worker.is_some();
    let mut controls = row().w_full().h(44.).px(8.).items_center().justify_end().window_drag().child(
        iconbtn(t, "minimize", &i::MINUS, 16., Default::default())
            .label("Minimize")
            .no_window_drag()
            .on_press_tx(|_: &mut Setup, tx| tx.minimize()),
    );
    if !busy {
        controls = controls.child(
            iconbtn(t, "close", &i::X, 16., Default::default())
                .label("Close")
                .no_window_drag()
                .on_press_tx(quit),
        );
    }

    let heading = if s.installed {
        "Lumen is ready"
    } else if busy {
        "Installing Lumen…"
    } else {
        "Install Lumen"
    };
    let page = col()
        .w_full()
        .h_full()
        .radius(t.radius_xl())
        .clip_rounded(t.radius_xl())
        .fill(t.c.background)
        .border(1., t.c.border)
        .items_center()
        .child(controls)
        .child(
            el().w_full()
                .h(80.)
                .center()
                .child(waveform(busy))
                .child(brand_mark_with_shadow(t, 64., false).radius(17.).absolute(228., 8.)),
        )
        .child(text(heading).font(font(26., 600.).tracking(-0.65)).color(t.c.foreground).mt(10.))
        .child(
            text(format!("Windows  ·  x64  ·  {}", env!("LUMEN_VERSION")))
                .font(font(13., 400.))
                .color(t.c.muted_foreground),
        );
    let mut body = col().w_full().grow(1.).px(32.).pt(24.).pb(28.).gap(12.);
    if busy {
        body = body.items_center().justify_center().role("status").child(
            text("Setting up Lumen for your Windows account.")
                .font(font(14., 400.))
                .color(t.c.muted_foreground),
        );
    } else {
        if !s.installed {
            let path = s.folder.to_string_lossy();
            let folder = row()
                .w_full()
                .items_center()
                .gap(12.)
                .child(ico(&i::FOLDER_OPEN, 18., t.c.muted_foreground))
                .child(
                    col()
                        .grow(1.)
                        .min_w(0.)
                        .gap(2.)
                        .child(text("Install location").font(font(14., 500.)).color(t.c.foreground))
                        .child(line(path.as_ref(), font(12., 400.), t.c.muted_foreground).label(path.to_string())),
                )
                .child(Btn::new("choose", "Change").small().build(t).on_press_tx(choose));
            let desktop = row()
                .w_full()
                .items_center()
                .gap(12.)
                .child(ico(&i::MONITOR, 18., t.c.muted_foreground))
                .child(text("Desktop shortcut").font(font(14., 500.)).color(t.c.foreground).grow(1.))
                .child(
                    kit::switch_for(t, "shortcut", s.shortcut, false, |s: &mut Setup| s.shortcut = !s.shortcut).label("Desktop shortcut"),
                );
            body = body.child(
                kit::surface(t, 16.)
                    .w_full()
                    .gap(14.)
                    .child(folder)
                    .child(el().w_full().h(1.).fill(t.c.border))
                    .child(desktop),
            );
        } else {
            body = body.child(
                col()
                    .grow(1.)
                    .center()
                    .gap(10.)
                    .child(ico(&i::CIRCLE_CHECK, 28., t.c.foreground))
                    .child(
                        text("Find Lumen Native in your Start menu.")
                            .font(font(14., 400.))
                            .color(t.c.muted_foreground),
                    ),
            );
        }
        if let Some(message) = s.error {
            body = body.child(text(message).font(font(13., 500.)).color(t.c.destructive).role("alert").wrap());
        }
        let action = if s.installed {
            Btn::new("open", "Open Lumen")
                .icon(&i::PLAY_FILLED)
                .primary()
                .build(t)
                .on_press_tx(launch)
        } else {
            Btn::new("install", if s.error.is_some() { "Try again" } else { "Install" })
                .icon(&i::DOWNLOAD)
                .primary()
                .build(t)
                .on_press_tx(install)
        };
        body = body.child(el().grow(1.)).child(
            row()
                .w_full()
                .items_center()
                .justify_between()
                .child(
                    Btn::new("cancel", if s.installed { "Done" } else { "Cancel" })
                        .ghost()
                        .build(t)
                        .on_press_tx(quit),
                )
                .child(action.default_button().h(36.).min_w(112.)),
        );
    }
    page.child(body)
}
