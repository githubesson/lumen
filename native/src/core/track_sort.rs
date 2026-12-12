//! `core/src/track-sort.ts`: display-only sorting for playlist track lists
//! (never the saved order), and [`TitleKeys`], the stand-in for
//! `Intl.Collator(undefined, { sensitivity: "base", numeric: true })`.

use std::cmp::Ordering;

use crate::api::{PlaylistTrackEntry, TrackListItem};

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Default)]
pub enum SortKey {
    #[default]
    Custom,
    Title,
    Duration,
    Plays,
}

impl SortKey {
    /// `SORT_DEFAULT_ASC`: ascending for names and lengths; play counts
    /// read best biggest-first.
    pub fn default_asc(self) -> bool {
        !matches!(self, SortKey::Plays)
    }
}

fn is_emoji(c: char) -> bool {
    matches!(c as u32,
        0x1F000..=0x1FFFF | 0x2600..=0x27BF | 0x2B00..=0x2BFF | 0x2300..=0x23FF | 0xFE00..=0xFE0F | 0x200D | 0x20E3)
}

/// `sortTitleKey`: emoji stripped and whitespace collapsed, so "🔥 Song"
/// sorts under S; the original when nothing would be left.
fn clean_title(title: &str, key: &mut String) {
    key.clear();
    let mut space = false;
    for c in title.chars().filter(|c| !is_emoji(*c)) {
        if c.is_whitespace() {
            space = !key.is_empty();
        } else {
            if space {
                key.push(' ');
                space = false;
            }
            key.push(c);
        }
    }
    if key.is_empty() { key.push_str(title); }
}

#[cfg(test)]
pub fn sort_title_key(title: &str) -> String {
    let mut key = String::new();
    clean_title(title, &mut key);
    key
}

/// The track fields the comparator needs, whatever row type wraps them.
pub trait SortableTrack {
    fn sort_duration_ms(&self) -> u64;
    fn sort_play_count(&self) -> Option<u64> {
        None
    }
}

impl SortableTrack for PlaylistTrackEntry {
    fn sort_duration_ms(&self) -> u64 {
        self.duration_ms
    }
    fn sort_play_count(&self) -> Option<u64> {
        self.play_count
    }
}

impl SortableTrack for TrackListItem {
    fn sort_duration_ms(&self) -> u64 {
        self.duration_ms
    }
}

/// `compareSortableTracks`, with folded title keys the caller
/// computed once.
pub fn compare_with_title_keys<A: SortableTrack, B: SortableTrack>(
    a: &A,
    b: &B,
    key: SortKey,
    title_a: &[u8],
    title_b: &[u8],
) -> Ordering {
    let by_title = || title_a.cmp(title_b);
    match key {
        SortKey::Title => by_title(),
        SortKey::Duration => a.sort_duration_ms().cmp(&b.sort_duration_ms()).then_with(by_title),
        SortKey::Plays => a.sort_play_count().unwrap_or(0).cmp(&b.sort_play_count().unwrap_or(0)).then_with(by_title),
        SortKey::Custom => Ordering::Equal,
    }
}

/// Base letter of a Latin letter with a diacritic (`sensitivity: "base"`).
fn base_letter(c: char) -> char {
    match c {
        'à'..='å' | 'ā' | 'ă' | 'ą' => 'a',
        'ç' | 'ć' | 'ĉ' | 'ċ' | 'č' => 'c',
        'ď' | 'đ' => 'd',
        'è'..='ë' | 'ē' | 'ĕ' | 'ė' | 'ę' | 'ě' => 'e',
        'ĝ' | 'ğ' | 'ġ' | 'ģ' => 'g',
        'ĥ' | 'ħ' => 'h',
        'ì'..='ï' | 'ĩ' | 'ī' | 'ĭ' | 'į' | 'ı' => 'i',
        'ĵ' => 'j',
        'ķ' => 'k',
        'ĺ' | 'ļ' | 'ľ' | 'ŀ' | 'ł' => 'l',
        'ñ' | 'ń' | 'ņ' | 'ň' => 'n',
        'ò'..='ö' | 'ø' | 'ō' | 'ŏ' | 'ő' => 'o',
        'ŕ' | 'ŗ' | 'ř' => 'r',
        'ś' | 'ŝ' | 'ş' | 'š' => 's',
        'ţ' | 'ť' | 'ŧ' => 't',
        'ù'..='ü' | 'ũ' | 'ū' | 'ŭ' | 'ů' | 'ű' | 'ų' => 'u',
        'ŵ' => 'w',
        'ý' | 'ÿ' | 'ŷ' => 'y',
        'ź' | 'ż' | 'ž' => 'z',
        other => other,
    }
}

/// Contiguous sort keys, discarded after the index sort. Byte comparison
/// avoids walking every shared prefix and parsing its numbers at each tie.
pub struct TitleKeys {
    bytes: Vec<u8>,
    offsets: Vec<usize>,
}

impl TitleKeys {
    pub fn new(rows: &[PlaylistTrackEntry]) -> Self {
        let mut bytes = Vec::with_capacity(rows.len() * 48);
        let mut offsets = Vec::with_capacity(rows.len() + 1);
        let mut cleaned = String::new();
        for row in rows {
            offsets.push(bytes.len());
            clean_title(&row.title, &mut cleaned);
            append_key(&cleaned, &mut bytes);
        }
        offsets.push(bytes.len());
        Self { bytes, offsets }
    }

    pub fn get(&self, index: usize) -> &[u8] {
        &self.bytes[self.offsets[index]..self.offsets[index + 1]]
    }
}

fn append_key(title: &str, bytes: &mut Vec<u8>) {
    let mut chars = title.chars().flat_map(char::to_lowercase).map(base_letter).peekable();
    while let Some(c) = chars.next() {
        if c.is_ascii_digit() {
            // All ASCII digits sort before other numeric characters. Compare
            // runs by significant length then by digits, without integer overflow.
            bytes.extend_from_slice(&[1, b'0']);
            let at = bytes.len();
            bytes.extend_from_slice(&0usize.to_be_bytes());
            let start = bytes.len();
            let mut digit = c;
            loop {
                if digit != '0' || bytes.len() > start { bytes.push(digit as u8); }
                let Some(next) = chars.next_if(char::is_ascii_digit) else { break };
                digit = next;
            }
            let len = bytes.len() - start;
            bytes[at..start].copy_from_slice(&len.to_be_bytes());
        } else {
            // UTF-8 byte order is Unicode scalar order, within each class.
            bytes.push(class(c));
            bytes.extend_from_slice(c.encode_utf8(&mut [0; 4]).as_bytes());
        }
    }
}

#[cfg(test)]
fn folded_title(title: &str) -> Vec<u8> {
    let mut bytes = Vec::new();
    append_key(&sort_title_key(title), &mut bytes);
    bytes
}

/// Root-collation class: whitespace and punctuation, then digits, then letters.
fn class(c: char) -> u8 {
    if c.is_alphabetic() {
        2
    } else if c.is_numeric() {
        1
    } else {
        0
    }
}

/// `Intl.Collator(undefined, { sensitivity: "base", numeric: true })`,
/// near enough for titles: case and accents ignored, digit runs compared by
/// value, punctuation before digits before letters.
#[cfg(test)]
pub fn collate(a: &str, b: &str) -> Ordering {
    let fold = |s: &str| s.chars().flat_map(char::to_lowercase).map(base_letter).collect::<Vec<_>>();
    compare_folded(&fold(a), &fold(b))
}

#[cfg(test)]
fn significant(digits: &[char]) -> &[char] {
    &digits[digits.iter().take_while(|&&d| d == '0').count()..]
}

#[cfg(test)]
fn compare_folded(a: &[char], b: &[char]) -> Ordering {
    let (mut i, mut j) = (0, 0);
    while i < a.len() && j < b.len() {
        let (ca, cb) = (a[i], b[j]);
        if ca.is_ascii_digit() && cb.is_ascii_digit() {
            let si = i;
            while i < a.len() && a[i].is_ascii_digit() {
                i += 1;
            }
            let sj = j;
            while j < b.len() && b[j].is_ascii_digit() {
                j += 1;
            }
            let na = significant(&a[si..i]);
            let nb = significant(&b[sj..j]);
            let ord = na.len().cmp(&nb.len()).then_with(|| na.cmp(nb));
            if ord != Ordering::Equal {
                return ord;
            }
            continue;
        }
        let ord = class(ca).cmp(&class(cb)).then_with(|| ca.cmp(&cb));
        if ord != Ordering::Equal {
            return ord;
        }
        i += 1;
        j += 1;
    }
    (a.len() - i).cmp(&(b.len() - j))
}

#[cfg(test)]
mod tests {
    use super::*;

    struct T(&'static str, u64, Option<u64>);
    impl SortableTrack for T {
        fn sort_duration_ms(&self) -> u64 {
            self.1
        }
        fn sort_play_count(&self) -> Option<u64> {
            self.2
        }
    }
    impl Clone for T {
        fn clone(&self) -> T {
            T(self.0, self.1, self.2)
        }
    }

    // shared-helpers.test.ts: track sorting
    #[test]
    fn strips_emoji() {
        assert_eq!(sort_title_key("🔥 Song"), "Song");
        assert_eq!(sort_title_key("🎵🎵"), "🎵🎵");
        assert_eq!(sort_title_key("  A   B "), "A B");
    }

    #[test]
    fn breaks_ties_on_title() {
        let cmp = |a: &T, b: &T, key| compare_with_title_keys(a, b, key, &folded_title(a.0), &folded_title(b.0));
        let (a, b) = (T("B", 100, Some(5)), T("A", 100, Some(5)));
        assert_eq!(cmp(&a, &b, SortKey::Duration), Ordering::Greater);
        assert_eq!(cmp(&a, &b, SortKey::Plays), Ordering::Greater);
        assert_eq!(cmp(&a, &b, SortKey::Custom), Ordering::Equal);
        let (a, b) = (T("A", 1, None), T("B", 1, Some(3)));
        assert_eq!(cmp(&a, &b, SortKey::Plays), Ordering::Less);
    }

    #[test]
    fn collates_like_intl() {
        assert_eq!(collate("apple", "Apple"), Ordering::Equal);
        assert_eq!(collate("École", "ecole"), Ordering::Equal);
        assert_eq!(collate("Track 2", "Track 10"), Ordering::Less);
        assert_eq!(collate("b", "A"), Ordering::Greater);
        assert_eq!(collate("(Intro)", "Alpha"), Ordering::Less);
        assert_eq!(collate("9 Lives", "Alpha"), Ordering::Less);
        assert_eq!(collate("Song", "Song 2"), Ordering::Less);
        assert_eq!(collate("A000 B02", "a0 b2"), Ordering::Equal);
        assert_eq!(collate("X1", "X999999999999999999999999"), Ordering::Less);
        assert_eq!(collate("X02a", "x2b"), Ordering::Less);
        assert_eq!(folded_title("   🎵É  🎵  12 "), folded_title("e 12"));
    }

    #[test]
    fn byte_order_matches_the_character_comparator() {
        let parts = ["", "  ", "🔥", "K", "É", "👩‍🎤", "İ", "a", "!", "[", "0", "00", "03", "٣", "11", "一", "𐒡", "½", "999999999999999999999999"];
        let titles: Vec<_> = parts.iter().flat_map(|x| parts.iter().map(move |y| format!("{x}{y}"))).collect();
        let keys: Vec<_> = titles.iter().map(|t| folded_title(t)).collect();
        let clean: Vec<_> = titles.iter().map(|t| sort_title_key(t)).collect();
        for (i, a) in clean.iter().enumerate() {
            for (j, b) in clean.iter().enumerate() {
                assert_eq!(keys[i].cmp(&keys[j]), collate(a, b), "{a:?} vs {b:?}");
            }
        }
    }

    #[test]
    fn compares_by_key() {
        let items = vec![T("b", 3, Some(1)), T("🔥 a", 1, Some(9)), T("C", 2, None)];
        let sorted = |key: SortKey, asc: bool| {
            let mut v = items.clone();
            v.sort_by(|a, b| {
                let ord = compare_with_title_keys(a, b, key, &folded_title(a.0), &folded_title(b.0));
                if asc { ord } else { ord.reverse() }
            });
            v.into_iter().map(|t| t.0).collect::<Vec<_>>()
        };
        assert_eq!(sorted(SortKey::Custom, true), ["b", "🔥 a", "C"]);
        assert_eq!(sorted(SortKey::Title, true), ["🔥 a", "b", "C"]);
        assert_eq!(sorted(SortKey::Duration, false), ["b", "C", "🔥 a"]);
        assert_eq!(sorted(SortKey::Plays, SortKey::Plays.default_asc()), ["🔥 a", "b", "C"]);
        assert!(SortKey::Title.default_asc() && !SortKey::Plays.default_asc());
    }
}
