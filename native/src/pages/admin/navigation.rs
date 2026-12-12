//! Admin tabs, in the same order as `Admin.tsx`.

use rune::{Cursor, El, Icon, col, row, text};

use crate::app::App;
use crate::route::Location;
use crate::theme::Theme;
use crate::ui::{css_border_bottom, font, ico, icons as i};

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Section {
    #[default]
    Library,
    Tidal,
    Imports,
    Users,
    Invites,
}

const SECTIONS: [(Section, &str, &str, &Icon); 5] = [
    (Section::Library, "library", "Folders", &i::FOLDER_OPEN),
    (Section::Tidal, "tidal", "TIDAL", &i::MUSIC),
    (Section::Imports, "imports", "Imports", &i::DOWNLOAD),
    (Section::Users, "users", "Users", &i::USERS),
    (Section::Invites, "invites", "Invites", &i::TICKET),
];

impl Section {
    pub(super) fn parse(value: Option<&str>) -> Self {
        SECTIONS.iter().find(|(_, id, ..)| Some(*id) == value).map_or(Self::Library, |s| s.0)
    }
}

pub(super) fn tabs(t: &Theme, current: Section, width: f32) -> El {
    let narrow = width < 600.0;
    let gap = if narrow { 8.0 } else { 24.0 };
    let mut nav = row().w(width).gap(gap).role("navigation").label("Admin section");
    for (section, id, label, icon) in SECTIONS {
        let active = section == current;
        let ink = if active { t.c.foreground } else { t.c.muted_foreground };
        let glyph = ico(icon, 16.0, ink).group_color(t.c.foreground);
        let name = text(label).font(font(if narrow { 12.0 } else { 14.0 }, 500.0)).color(ink).group_color(t.c.foreground);
        let mut tab = if narrow {
            col().w((width - 4.0 * gap) / 5.0).h(52.0).gap(4.0).center()
        } else {
            row().h(40.0).px(4.0).gap(8.0).items_center()
        };
        if active {
            tab = css_border_bottom(tab, 2.0, t.c.foreground);
        }
        nav = nav.child(
            tab.key(format!("admin-section-{id}"))
                .role("link")
                .label(if active { format!("{label}, current page") } else { label.to_string() })
                .cursor(Cursor::Pointer)
                .focusable(true)
                .hover_group()
                .child(glyph)
                .child(name)
                .on_press(move |app: &mut App| {
                    if section != app.pages.admin.section {
                        app.navigate(Location::parse("/admin").with("section", (section != Section::Library).then_some(id)));
                    }
                }),
        );
    }
    css_border_bottom(nav, 1.0, t.c.border)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn tab_links_round_trip_and_unknown_sections_open_folders() {
        for (section, id, ..) in SECTIONS {
            assert_eq!(section, Section::parse(Some(id)));
        }
        assert_eq!(Section::Library, Section::parse(None));
        assert_eq!(Section::Library, Section::parse(Some("unknown")));
    }
}
