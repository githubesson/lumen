//! `usePaginatedList` + `LoadMoreSentinel`: a list loaded a page at a time,
//! with race-safe resets (a page that lands after a newer reset is dropped),
//! the previous resource's rows kept up while the next one loads (`stale`),
//! and the next page fetched when the bottom of the list nears the window.

use std::sync::Arc;

use rune::{El, el};

pub use crate::api::Page as PageResult;
use crate::api::{ApiResult, Client, SearchOffsets, error_message};
use crate::app::App;
use crate::theme::Theme;

pub type Fetch<T> = Arc<dyn Fn(&Client, usize, usize, Option<&SearchOffsets>) -> ApiResult<PageResult<T>> + Send + Sync>;

/// Where a list's state lives in the app.
pub type Slot<T, R = Vec<T>> = fn(&mut App) -> &mut Paged<T, R>;

/// Most pages use the response vector directly. Mixed searches move each
/// result into the list where it will be displayed.
pub trait Rows<T>: Default {
    fn len(&self) -> usize;
    fn append_page(&mut self, items: Vec<T>);

    /// Only a stable, ordered snapshot can be compared on the fetch worker.
    fn snapshot(&self) -> Option<Arc<Vec<T>>> { None }

    fn replace_from(&mut self, prefix: usize, items: Vec<T>) {
        debug_assert_eq!(prefix, 0);
        *self = Self::default();
        self.append_page(items);
    }
}

impl<T> Rows<T> for Vec<T> {
    fn len(&self) -> usize {
        self.len()
    }

    fn append_page(&mut self, items: Vec<T>) {
        if self.is_empty() {
            *self = items;
        } else {
            self.extend(items);
        }
    }
}

/// When a list is playing, appending a page must leave the player's old
/// snapshot alone. The common unshared case still moves the page in place.
impl<T: Clone> Rows<T> for Arc<Vec<T>> {
    fn len(&self) -> usize {
        self.as_ref().len()
    }

    fn append_page(&mut self, items: Vec<T>) {
        if !items.is_empty() {
            Arc::make_mut(self).append_page(items);
        }
    }

    fn snapshot(&self) -> Option<Arc<Vec<T>>> { Some(self.clone()) }

    fn replace_from(&mut self, prefix: usize, items: Vec<T>) {
        if prefix == 0 {
            *self = Arc::new(items);
        } else if let Some(rows) = Arc::get_mut(self) {
            rows.truncate(prefix);
            rows.extend(items);
        } else {
            // A playing queue still owns the old rows. Copy only the part
            // that survives the refresh, leaving playback untouched.
            let mut rows = Vec::with_capacity(prefix + items.len());
            rows.extend_from_slice(&self[..prefix]);
            rows.extend(items);
            *self = Arc::new(rows);
        }
    }
}

enum Update {
    Append,
    ReplaceFrom(usize),
}

pub struct Paged<T, R = Vec<T>> {
    pub items: Option<R>,
    /// Warnings belong to the loaded query, including during a stale view.
    pub warnings: Vec<String>,
    pub total: Option<u64>,
    pub has_more: bool,
    pub loading_more: bool,
    pub error: Option<String>,
    /// The resource (sort, search type + query) asked for, and the one the
    /// items on screen came from.
    pub key: String,
    pub loaded_key: Option<String>,
    pub page_size: usize,
    seq: u64,
    loading: bool,
    next_offsets: Option<SearchOffsets>,
    fetch: Option<Fetch<T>>,
    /// The bottom sentinel is within reach of the window.
    pub near_end: bool,
    /// When the shown rows were last read from the server.
    pub loaded_at: Option<std::time::Instant>,
    pub revision: u64,
}

impl<T, R: Rows<T>> Paged<T, R> {
    pub fn new(page_size: usize) -> Self {
        Paged {
            items: None,
            total: None,
            has_more: false,
            loading_more: false,
            error: None,
            key: String::new(),
            loaded_key: None,
            page_size,
            seq: 0,
            loading: false,
            next_offsets: None,
            fetch: None,
            warnings: Vec::new(),
            near_end: false,
            loaded_at: None,
            revision: 0,
        }
    }

    /// The rows on screen belong to another resource than the one asked for.
    pub fn stale(&self) -> bool {
        self.items.is_some() && self.loaded_key.as_deref() != Some(self.key.as_str())
    }

    pub fn len(&self) -> Option<usize> {
        self.items.as_ref().map(Rows::len)
    }

    /// The complete, current list for this exact query, never a partial
    /// page, an old sort or data awaiting a refresh.
    pub fn complete(&self, key: &str) -> Option<&R> {
        if self.loading || self.has_more || self.error.is_some() || self.key != key
            || self.loaded_key.as_deref() != Some(key)
            || self.loaded_at.is_none_or(|t| t.elapsed() >= super::POLL_INTERVAL)
        {
            return None;
        }
        let items = self.items.as_ref()?;
        (self.total == Some(items.len() as u64)).then_some(items)
    }

    /// Commit only after the whole request has succeeded. Keep the existing
    /// list on errors and move the response buffers on success.
    fn commit(&mut self, page: PageResult<T>, last: usize, update: Update) {
        let start = match update { Update::Append => self.len().unwrap_or(0), Update::ReplaceFrom(prefix) => prefix };
        let more = more_after(&page, last, start + page.items.len());
        self.has_more = more;
        self.total = if page.next_offsets.is_some() && more { None } else { Some(page.total) };
        self.next_offsets = page.next_offsets;
        if let Update::ReplaceFrom(prefix) = update {
            self.warnings.clear();
            self.loaded_at = Some(std::time::Instant::now());
            if self.len() != Some(prefix) || !page.items.is_empty() {
                self.items.get_or_insert_with(R::default).replace_from(prefix, page.items);
                self.revision = crate::resource::ticket();
            }
        } else {
            self.items.get_or_insert_with(R::default).append_page(page.items);
            self.revision = crate::resource::ticket();
        }
        if !page.warnings.is_empty() {
            self.warnings = crate::api::search::merge_search_warnings(&self.warnings, &page.warnings);
        }
        self.loaded_key = Some(self.key.clone());
        self.error = None;
    }
}

/// Start over for `key` with `fetch` (a new sort or query, or a revisit).
/// With `keep_previous` the current rows stay up (stale) until the first
/// page lands; otherwise a changed key drops back to loading.
pub fn reload<T: Send + 'static, R: Rows<T> + 'static>(
    app: &mut App,
    slot: Slot<T, R>,
    key: String,
    fetch: Fetch<T>,
    keep_previous: bool,
) {
    let p = slot(app);
    p.error = None;
    if p.key != key && !keep_previous && p.loaded_key.as_deref() != Some(key.as_str()) {
        p.items = None;
        p.revision = 0;
        p.total = None;
    }
    p.key = key;
    p.fetch = Some(fetch);
    p.seq = crate::resource::ticket();
    p.loading_more = false;
    p.has_more = false;
    p.next_offsets = None;
    run(app, slot, 0, true);
}

/// The next page, when there is one and nothing is loading.
pub fn load_more<T: Send + 'static, R: Rows<T> + 'static>(app: &mut App, slot: Slot<T, R>) {
    let p = slot(app);
    if p.loading || !p.has_more || p.stale() {
        return;
    }
    p.loading_more = true;
    let offset = p.len().unwrap_or(0);
    run(app, slot, offset, false);
}

fn run<T: Send + 'static, R: Rows<T> + 'static>(app: &mut App, slot: Slot<T, R>, offset: usize, reset: bool) {
    let Some(client) = app.client.as_ref().map(Client::for_session) else { return };
    let p = slot(app);
    let Some(fetch) = p.fetch.clone() else { return };
    p.loading = true;
    let seq = p.seq;
    let limit = p.page_size;
    let offsets = if reset { None } else { p.next_offsets.clone() };
    app.net.run(
        move || fetch(&client, limit, offset, offsets.as_ref()),
        move |app, result| {
            let p = slot(app);
            if p.seq != seq {
                return;
            }
            p.loading = false;
            p.loading_more = false;
            match result {
                Ok(page) => {
                    if !reset && page.next_offsets.is_some() && page.next_offsets == p.next_offsets {
                        // A repeated cursor would ask for this page forever.
                        p.has_more = false;
                        return;
                    }
                    let last = page.items.len();
                    p.commit(page, last, if reset { Update::ReplaceFrom(0) } else { Update::Append });
                }
                Err(e) => {
                    p.error = Some(error_message(&e, "Failed to load."));
                    if reset && p.len().unwrap_or(0) == 0 {
                        p.items = Some(R::default());
                        if p.stale() {
                            p.warnings.clear();
                        }
                        p.loaded_key = Some(p.key.clone());
                    }
                }
            }
        },
    );
}

/// Whether a list goes on past its first `loaded` rows, `page` being the
/// last one read (`last` rows long): a search's offsets say so; otherwise
/// the total does, but an empty offset page can't make progress, so it ends
/// the list even when a stale total claims more (or a visible sentinel would
/// ask for the same empty page forever).
fn more_after<T>(page: &PageResult<T>, last: usize, loaded: usize) -> bool {
    match &page.next_offsets {
        Some(o) => !o.is_empty(),
        None => last > 0 && (loaded as u64) < page.total,
    }
}

/// The quiet refresh (the poll's, and a library change seen again later):
/// the rows shown, read again from the top in batches of up to 1000 (page
/// after page, or a search's offsets, until as many as were shown) and put
/// in their place without a loading state, so the list keeps its scroll
/// and what was loaded past the first page. Failures keep what's there.
/// False when a load already running (a reload, a page more) kept it from
/// starting, for a caller that must have it to try again; true otherwise.
pub fn revalidate<T: PartialEq + Send + Sync + 'static, R: Rows<T> + 'static>(app: &mut App, slot: Slot<T, R>) -> bool {
    let Some(client) = app.client.as_ref().map(Client::for_session) else { return true };
    let p = slot(app);
    let Some(fetch) = p.fetch.clone() else { return true };
    if p.loading {
        return false;
    }
    if p.stale() {
        return true;
    }
    let shown = p.len().unwrap_or(0);
    let old = p.items.as_ref().and_then(Rows::snapshot);
    let limit = p.page_size.max(shown.min(1000));
    p.loading = true;
    let seq = p.seq;
    app.net.run(
        move || -> ApiResult<(PageResult<T>, usize, usize)> {
            let mut page = fetch(&client, limit, 0, None)?;
            // Drop matching pages as soon as they're read. An unchanged
            // refresh needs just one page of scratch space. On the first
            // difference, keep the remaining suffix for one atomic commit.
            let mut prefix = 0;
            let mut items = Vec::new();
            // Every page's warnings, not just the last one's: a stream that
            // failed on the first page isn't asked again on the next.
            let mut warnings = std::mem::take(&mut page.warnings);
            let mut last;
            loop {
                last = page.items.len();
                let loaded = prefix + items.len() + last;
                let more = loaded < shown && more_after(&page, last, loaded);
                if items.is_empty() && old.as_ref().is_some_and(|rows| rows.get(prefix..loaded) == Some(&page.items)) {
                    prefix = loaded;
                    page.items = Vec::new();
                } else if items.is_empty() {
                    items = std::mem::take(&mut page.items);
                    if more { items.reserve_exact(shown - loaded); }
                } else {
                    items.append(&mut page.items);
                }
                if !more { break; }
                let previous = page.next_offsets.take();
                page = fetch(&client, limit, loaded, previous.as_ref())?;
                if previous.is_some() && page.next_offsets == previous {
                    return Err(crate::api::ApiError::transport("Search cursor did not advance"));
                }
                warnings = crate::api::search::merge_search_warnings(&warnings, &page.warnings);
            }
            page.items = items;
            page.warnings = warnings;
            Ok((page, last, prefix))
        },
        move |app, result| {
            let p = slot(app);
            if p.seq != seq {
                return;
            }
            p.loading = false;
            let Ok((page, last, prefix)) = result else { return };
            p.commit(page, last, Update::ReplaceFrom(prefix));
            // A scroll to the end while this was out found the list busy
            // (`load_more` waits for no one), and the sentinel only speaks
            // up again when it leaves and comes back: load the page now.
            if p.near_end && p.has_more {
                load_more(app, slot);
            }
        },
    );
    true
}

/// `LoadMoreSentinel`: an inert band over the list's last 1200 px that is
/// "on screen" (half showing) once the list's end is within 600 px of the
/// window's bottom, as the web's 600 px root margin. Mount it last, in a
/// container with the list. Plus the "Loading more…" line.
pub fn sentinel<T: Send + 'static, R: Rows<T> + 'static>(t: &Theme, key: &str, p: &Paged<T, R>, slot: Slot<T, R>) -> Vec<El> {
    let mut out = Vec::new();
    if p.has_more {
        out.push(
            el().key(format!("{key}-sentinel"))
                .pin(Some(0.0), None, Some(0.0), Some(0.0))
                .h(1200.0)
                .inert()
                .on_visible(move |app: &mut App, on, _tx| {
                    slot(app).near_end = on;
                    if on {
                        load_more(app, slot);
                    }
                }),
        );
    }
    if p.loading_more {
        out.push(crate::ui::kit::loading_state(t, "Loading more…"));
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::TrackListItem;
    use std::sync::Mutex;

    /// A search's pages (80 rows at most, of 250), each read from the
    /// offsets the one before returned; the offsets it was asked from, logged.
    fn search_like(log: Arc<Mutex<Vec<Option<u64>>>>) -> Fetch<TrackListItem> {
        Arc::new(move |_, limit, _, offsets| {
            let from = offsets.map(|o| o["local"]);
            log.lock().unwrap().push(from);
            let from = from.unwrap_or(0) as usize;
            let to = (from + limit.min(80)).min(250);
            let next = if to < 250 { SearchOffsets::from([("local".to_string(), to as u64)]) } else { SearchOffsets::new() };
            let items = (from..to).map(|i| TrackListItem { id: format!("t{i}"), ..Default::default() }).collect();
            Ok(PageResult { items, total: 0, next_offsets: Some(next), warnings: Vec::new() })
        })
    }

    #[test]
    fn a_quiet_refresh_reads_every_search_page_shown_again() {
        let mut app = App::for_tests(Some(Client::new("http://127.0.0.1:9", None)));
        let slot: Slot<TrackListItem, Arc<Vec<TrackListItem>>> = |a| &mut a.pages.library.tracks;
        let log = Arc::new(Mutex::new(Vec::new()));
        reload(&mut app, slot, "q".into(), search_like(log.clone()), true);
        while crate::net::Net::drain(&mut app) {}
        load_more(&mut app, slot);
        while crate::net::Net::drain(&mut app) {}
        assert_eq!(slot(&mut app).len(), Some(160));
        let playing = slot(&mut app).items.clone().unwrap();
        let revision = slot(&mut app).revision;
        log.lock().unwrap().clear();
        revalidate(&mut app, slot);
        while crate::net::Net::drain(&mut app) {}
        assert_eq!(*log.lock().unwrap(), [None, Some(80)]);
        let p = slot(&mut app);
        assert!(Arc::ptr_eq(&playing, p.items.as_ref().unwrap()));
        assert_eq!(revision, p.revision);
        let ids: Vec<&str> = p.items.iter().flat_map(|items| items.iter()).map(|t| t.id.as_str()).collect();
        assert_eq!((ids.len(), ids[159], p.has_more), (160, "t159", true));
        assert_eq!(p.next_offsets.as_ref().map(|o| o["local"]), Some(160));
    }

    #[test]
    fn refresh_replaces_a_changed_suffix_atomically_without_touching_playback() {
        let mut app = App::for_tests(Some(Client::new("http://127.0.0.1:9", None)));
        let slot: Slot<TrackListItem, Arc<Vec<TrackListItem>>> = |a| &mut a.pages.library.tracks;
        let fetch = |total: usize, fail: bool| -> Fetch<TrackListItem> {
            Arc::new(move |_, _, offset, _| {
                if offset == 4 && fail { return Err(crate::api::ApiError::transport("offline")); }
                let items = (offset..(offset + 2).min(total)).map(|i| TrackListItem {
                    id: i.to_string(),
                    title: if i == 3 && total != 6 { "changed".into() } else { i.to_string() },
                    ..Default::default()
                }).collect();
                Ok(PageResult { items, total: total as u64, next_offsets: None, warnings: Vec::new() })
            })
        };
        reload(&mut app, slot, "all".into(), fetch(6, false), false);
        app.settle_sync();
        for _ in 0..2 {
            load_more(&mut app, slot);
            app.settle_sync();
        }
        let playing = slot(&mut app).items.clone().unwrap();
        let revision = slot(&mut app).revision;
        for (total, fail) in [(5, true), (5, false), (2, false), (0, false)] {
            slot(&mut app).fetch = Some(fetch(total, fail));
            assert!(revalidate(&mut app, slot));
            app.settle_sync();
            let p = slot(&mut app);
            let current = p.items.as_ref().unwrap();
            if fail {
                assert!(Arc::ptr_eq(&playing, current));
                assert_eq!(p.revision, revision);
                continue;
            }
            assert_ne!(p.revision, revision);
            assert_eq!(current.len(), total);
            assert_eq!(p.total, Some(total as u64));
            assert!(!p.has_more);
            assert_eq!(current.get(3).map(|t| t.title.as_str()), (total > 3).then_some("changed"));
            assert_eq!(playing[3].title, "3");
            assert_eq!(playing.len(), 6);
        }
    }

    #[test]
    fn a_stalled_search_cursor_neither_loops_nor_replaces_a_good_list() {
        let mut app = App::for_tests(Some(Client::new("http://127.0.0.1:9", None)));
        let slot: Slot<TrackListItem, Arc<Vec<TrackListItem>>> = |a| &mut a.pages.library.tracks;
        reload(&mut app, slot, "q".into(), search_like(Arc::new(Mutex::new(Vec::new()))), true);
        app.settle_sync();
        let original = slot(&mut app).items.clone().unwrap();
        let fetch: Fetch<TrackListItem> = Arc::new(|_, _, _, _| {
            Ok(PageResult {
                items: Vec::new(), total: 0, next_offsets: Some(SearchOffsets::from([("local".to_string(), 80)])), warnings: Vec::new(),
            })
        });
        slot(&mut app).fetch = Some(fetch);
        revalidate(&mut app, slot);
        app.settle_sync();
        load_more(&mut app, slot);
        app.settle_sync();
        let p = slot(&mut app);
        assert!(Arc::ptr_eq(&original, p.items.as_ref().unwrap()));
        assert!(!p.has_more);
    }

    #[test]
    fn a_quiet_refresh_says_when_a_running_load_kept_it_out() {
        let mut app = App::for_tests(Some(Client::new("http://127.0.0.1:9", None)));
        let slot: Slot<TrackListItem, Arc<Vec<TrackListItem>>> = |a| &mut a.pages.library.tracks;
        reload(&mut app, slot, "q".into(), search_like(Arc::new(Mutex::new(Vec::new()))), true);
        assert!(!revalidate(&mut app, slot), "started over a load still out");
        while crate::net::Net::drain(&mut app) {}
        assert!(revalidate(&mut app, slot));
    }

    #[test]
    fn a_quiet_refresh_loads_the_next_page_a_scroll_asked_for_meanwhile() {
        let mut app = App::for_tests(Some(Client::new("http://127.0.0.1:9", None)));
        let slot: Slot<TrackListItem, Arc<Vec<TrackListItem>>> = |a| &mut a.pages.library.tracks;
        reload(&mut app, slot, "q".into(), search_like(Arc::new(Mutex::new(Vec::new()))), true);
        while crate::net::Net::drain(&mut app) {}
        assert_eq!(slot(&mut app).len(), Some(80));
        // The sentinel came into view while the refresh was out.
        assert!(revalidate(&mut app, slot));
        slot(&mut app).near_end = true;
        load_more(&mut app, slot); // turned away: the refresh holds the list
        while crate::net::Net::drain(&mut app) {}
        assert_eq!(slot(&mut app).len(), Some(160));
    }
}
