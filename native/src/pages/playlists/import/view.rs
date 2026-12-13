use rune::{El, col, el, row, text};

use super::{Find, Match, PAGE_SIZE, Preview, Song, State, edit, reset, retry, save, search, start, state};
use crate::app::App;
use crate::format::fmt_duration_ms;
use crate::pages::playlists::logic::pluralize;
use crate::theme::Theme;
use crate::ui::blocks::page_header;
use crate::ui::forms::field;
use crate::ui::kit::{error_banner, switch};
use crate::ui::{Btn, css_border_top, font, input_with};

pub(crate) fn view(app: &App, t: &Theme) -> El {
    let s = &app.pages.playlists.import;
    let count = s.preview.as_ref().map(|p| pluralize(p.rows.len(), "track"));
    let form = match &s.preview {
        None => link(t, s),
        Some(p) => review(t, s, p),
    };
    col()
        .key("playlist-import-view")
        .w_full()
        .padding(t.pad())
        .gap(20.0)
        .child(page_header(t, "Import playlist", count.as_deref(), None))
        .child(form)
}

fn note(t: &Theme, s: &str) -> El {
    text(s).font(font(14.0, 400.0)).color(t.c.muted_foreground).wrap().w_full()
}

fn label(t: &Theme, s: &str) -> El {
    text(s).font(font(14.0, 400.0)).color(t.c.foreground).wrap().wrap_anywhere()
}

fn link(t: &Theme, s: &State) -> El {
    let input = input_with(t, "import-url", &s.url, "https://open.spotify.com/playlist/…", |f| {
        f.label("Playlist link")
            .disabled(s.busy)
            .on_edit(|a: &mut App| &mut state(a).url)
            .on_submit(|a: &mut App, _| start(a))
    });
    let toggle = row()
        .w_full()
        .items_center()
        .gap(16.0)
        .child(
            col()
                .w(0.0)
                .grow(1.0)
                .child(
                    text("Search TIDAL for missing tracks")
                        .font(font(14.0, 500.0))
                        .color(t.c.foreground)
                        .wrap(),
                )
                .child(
                    text("Send unmatched titles and artists to the server’s TIDAL search.")
                        .font(font(12.0, 400.0))
                        .color(t.c.muted_foreground)
                        .wrap(),
                ),
        )
        .child(
            switch(t, "import-tidal", s.tidal, s.busy, |a| {
                let s = state(a);
                s.tidal = !s.tidal;
            })
            .label("Search TIDAL for missing tracks"),
        );
    let mut form = col().w_full().max_w(576.0).gap(16.0)
        .child(note(t, "Bring a public playlist from Spotify, Apple Music, TIDAL, Deezer or YouTube into your library."))
        .child(field(t,"Playlist link",input,Some("Use the full link to a playlist with up to 1,000 tracks."),None).w_full())
        .child(toggle)
        .child(note(t, "Preview sends the link to Lab86, which stores a copy and creates a share link that works for 48 hours. Only import playlists you have permission to share."));
    if let Some(e) = &s.error {
        form = form.child(error_banner(t, e))
    }
    let primary = if s.failures >= 3 {
        Btn::new("import-retry", "Check again").primary().build(t).on_press(retry)
    } else if s.busy {
        let (done, total) = s.progress;
        label(
            t,
            &if total > 0 {
                format!("Matching tracks… {done} of {total}")
            } else {
                "Reading playlist…".into()
            },
        )
        .role("status")
    } else {
        Btn::new("import-start", "Preview playlist")
            .primary()
            .disabled(s.url.text.trim().is_empty())
            .build(t)
            .on_press(start)
    };
    let cancel = Btn::new("import-cancel", "Cancel")
        .ghost()
        .build(t)
        .on_press(|a: &mut App| if state(a).busy { reset(a) } else { a.back() });
    form.child(row().gap(8.0).items_center().flex_wrap().child(primary).child(cancel))
}

fn review(t: &Theme, s: &State, p: &Preview) -> El {
    let name = input_with(t, "import-name", &s.name, "", |f| {
        f.label("Name").disabled(s.busy).on_edit(|a: &mut App| &mut state(a).name)
    });
    let mut form = col().w_full().max_w(768.0).gap(16.0).child(
        field(
            t,
            "Name",
            name,
            Some("This creates a private playlist. Skipped tracks won’t be added."),
            None,
        )
        .w_full(),
    );
    if let Some(w) = &p.warning {
        form = form.child(note(t, w).role("status"))
    }
    let included = s.included.iter().filter(|v| **v).count();
    let remote = s.selected().filter(|(_, m)| m.id.starts_with("tidal:")).count();
    let skipped = p.rows.len() - included;
    let counts = format!("{} in library · {remote} on TIDAL · {skipped} skipped", included - remote);
    let filter = Btn::new("import-filter", if s.skipped_only { "Show all" } else { "Review skipped" })
        .small()
        .disabled(s.busy || (!s.skipped_only && skipped == 0))
        .build(t)
        .on_press(|a: &mut App| {
            let s = state(a);
            s.skipped_only = !s.skipped_only;
            s.set_page(0);
        });
    form = form.child(
        row()
            .w_full()
            .items_center()
            .gap(8.0)
            .flex_wrap()
            .child(label(t, &counts).role("status"))
            .child(el().grow(1.0))
            .child(filter),
    );
    if let Some(e) = &s.error {
        form = form.child(error_banner(t, e))
    }
    let title = if s.busy {
        "Importing…".into()
    } else {
        format!("Import {}", pluralize(included, "track"))
    };
    let submit = Btn::new("import-save", title)
        .primary()
        .disabled(s.busy || included == 0 || s.name.text.trim().is_empty())
        .build(t)
        .on_press(save);
    let back = Btn::new("import-back", "Back").ghost().disabled(s.busy).build(t).on_press(reset);
    form = form.child(row().gap(8.0).flex_wrap().child(submit).child(back));
    let count = if s.skipped_only { skipped } else { p.rows.len() };
    let pages = count.div_ceil(PAGE_SIZE);
    let current = s.page.min(pages.saturating_sub(1));
    if pages > 1 {
        form = form.child(
            row()
                .items_center()
                .gap(8.0)
                .child(
                    Btn::new("import-prev", "Previous")
                        .small()
                        .disabled(s.busy || current == 0)
                        .build(t)
                        .on_press(move |a: &mut App| state(a).set_page(current.saturating_sub(1))),
                )
                .child(label(t, &format!("Page {} of {pages}", current + 1)))
                .child(
                    Btn::new("import-next", "Next")
                        .small()
                        .disabled(s.busy || current + 1 == pages)
                        .build(t)
                        .on_press(move |a: &mut App| state(a).set_page(current + 1)),
                ),
        );
    }
    if count == 0 {
        return form.child(label(t, "All tracks included.").role("status"));
    }
    let mut list = col().w_full();
    for (i, r) in p
        .rows
        .iter()
        .enumerate()
        .filter(|(i, _)| !s.skipped_only || !s.included[*i])
        .skip(current * PAGE_SIZE)
        .take(PAGE_SIZE)
    {
        let song = describe(&r.song);
        let mut detail = "No match".to_string();
        let mut actions = row().gap(8.0);
        if let Some(m) = &r.candidate {
            detail = if s.included[i] {
                source(m).into()
            } else {
                format!("{} · {}", if r.review { "Check match" } else { "Skipped" }, source(m))
            };
            let candidate = describe(&m.song);
            if candidate != song {
                detail.push_str(&format!(" · {candidate}"))
            }
            actions = actions.child(
                Btn::new(format!("import-toggle-{i}"), if s.included[i] { "Skip" } else { "Include" })
                    .small()
                    .disabled(s.busy)
                    .build(t)
                    .on_press(move |a: &mut App| state(a).toggle(i)),
            );
        }
        let editing = s.find.as_ref().filter(|f| f.index == i);
        let action = if editing.is_some() {
            "Close"
        } else if r.candidate.is_some() {
            "Change"
        } else {
            "Find track"
        };
        actions = actions.child(
            Btn::new(format!("import-edit-{i}"), action)
                .small()
                .disabled(s.busy)
                .build(t)
                .on_press(move |a: &mut App| edit(a, i)),
        );
        let info = col()
            .w(240.0)
            .grow(1.0)
            .min_w(0.0)
            .child(
                text(format!("{}. {song}", i + 1))
                    .font(font(14.0, 500.0))
                    .color(t.c.foreground)
                    .w_full()
                    .wrap()
                    .wrap_anywhere(),
            )
            .child(
                text(detail)
                    .font(font(12.0, 400.0))
                    .color(t.c.muted_foreground)
                    .w_full()
                    .wrap()
                    .wrap_anywhere(),
            );
        let mut line = css_border_top(
            col().key(format!("import-row-{i}")).w_full().pt(13.0).pb(12.0).gap(12.0),
            1.0,
            t.c.border,
        )
        .child(row().w_full().items_center().gap(12.0).flex_wrap().child(info).child(actions));
        if let Some(find) = editing {
            line = line.child(find_track(t, s, find))
        }
        list = list.child(line);
    }
    form.child(list)
}

fn describe(song: &Song) -> String {
    let mut parts = vec![if song.title.is_empty() { "Untitled" } else { &song.title }];
    if !song.artist.is_empty() {
        parts.push(&song.artist)
    }
    if !song.album.is_empty() {
        parts.push(&song.album)
    }
    let duration = fmt_duration_ms(song.duration_ms);
    if song.duration_ms > 0 {
        parts.push(&duration)
    }
    parts.join(" · ")
}

fn source(m: &Match) -> &'static str {
    if m.id.starts_with("tidal:") { "TIDAL" } else { "Library" }
}

fn find_track(t: &Theme, s: &State, f: &Find) -> El {
    let input = input_with(t, "import-query", &s.query, "", |input| {
        input
            .label("Search tracks")
            .disabled(s.busy || f.busy)
            .on_edit(|a: &mut App| &mut state(a).query)
            .on_input_change(|a: &mut App, _| {
                if let Some(f) = &mut state(a).find {
                    f.results.clear();
                    f.message = None;
                }
            })
            .on_submit(|a: &mut App, _| search(a))
    });
    let go = Btn::new("import-search", if f.busy { "Searching…" } else { "Search" })
        .small()
        .disabled(s.busy || f.busy || s.query.text.trim().is_empty())
        .build(t)
        .on_press(search);
    let mut form = col().w_full().gap(8.0).child(
        row()
            .w_full()
            .items_center()
            .gap(8.0)
            .child(el().w(0.0).grow(1.0).child(input))
            .child(go),
    );
    if let Some(msg) = &f.message {
        form = form.child(note(t, msg).role("status"))
    }
    let i = f.index;
    for (n, m) in f.results.iter().enumerate() {
        let info = format!("{} · {}", source(m), describe(&m.song));
        form = form.child(
            row()
                .w_full()
                .gap(12.0)
                .items_center()
                .child(el().w(0.0).grow(1.0).child(label(t, &info).w_full()))
                .child(
                    Btn::new(format!("import-use-{n}"), "Use track")
                        .small()
                        .disabled(s.busy)
                        .build(t)
                        .on_press(move |a: &mut App| state(a).choose(i, n)),
                ),
        );
    }
    form
}
