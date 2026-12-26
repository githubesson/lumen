//! Apple's Now Playing and remote command centers. Rune polls the player on
//! the main thread. MediaPlayer callbacks only enqueue input and wake Rune.

use std::ptr::NonNull;
use std::sync::{Arc, OnceLock, mpsc::Sender};

use block2::RcBlock;
use objc2::{AnyThread, MainThreadMarker, rc::Retained, runtime::AnyObject};
use objc2_app_kit::NSImage;
use objc2_foundation::{NSData, NSDate, NSMutableDictionary, NSNumber, NSSize, NSString};
use objc2_media_player::*;

use super::{Button, NowPlaying, Shown};
use crate::api::Client;
use crate::net::{LateWaker, Pool};

pub(super) struct Session {
    buttons: Sender<Button>,
    waker: LateWaker,
    targets: Vec<(Retained<MPRemoteCommand>, Retained<AnyObject>)>,
    covers: Pool,
    pending: Option<Arc<OnceLock<Vec<u8>>>>,
    artwork: Option<Retained<MPMediaItemArtwork>>,
}

pub(super) fn start(buttons: Sender<Button>, waker: LateWaker) -> Option<Session> {
    MainThreadMarker::new()?;
    Some(Session {
        buttons,
        waker,
        targets: Vec::new(),
        covers: Pool::new("lumen-now-playing", 1),
        pending: None,
        artwork: None,
    })
}

impl Session {
    pub(super) fn show(&mut self, shown: &Shown, previous: &Shown, client: Option<&Client>) {
        if shown.track != previous.track {
            self.artwork = None;
            self.pending = shown
                .track
                .as_ref()
                .zip(client)
                .filter(|(track, _)| !track.artwork.is_empty())
                .map(|(track, client)| self.fetch_cover(client.clone(), client.url(&track.artwork)));
        }
        let Some(track) = &shown.track else {
            self.clear();
            return;
        };
        if self.targets.is_empty() {
            self.register();
        }
        let info = metadata(track, shown, self.artwork.as_deref(), &NSDate::date());
        // SAFETY: this session stays on the main thread. The dictionary uses
        // MediaPlayer's keys and corresponding NSString, NSNumber, NSDate and artwork values.
        unsafe {
            let commands = MPRemoteCommandCenter::sharedCommandCenter();
            commands.changePlaybackPositionCommand().setEnabled(shown.duration_us > 0);
            let center = MPNowPlayingInfoCenter::defaultCenter();
            center.setNowPlayingInfo(Some(&info));
            center.setPlaybackState(if shown.playing {
                MPNowPlayingPlaybackState::Playing
            } else {
                MPNowPlayingPlaybackState::Paused
            });
        }
    }

    fn register(&mut self) {
        // SAFETY: standard commands obtained from the shared center on the main thread.
        unsafe {
            let center = MPRemoteCommandCenter::sharedCommandCenter();
            self.bind(center.playCommand(), |_| Some(Button::Play));
            self.bind(center.pauseCommand(), |_| Some(Button::Pause));
            self.bind(center.togglePlayPauseCommand(), |_| Some(Button::Toggle));
            self.bind(center.nextTrackCommand(), |_| Some(Button::Next));
            self.bind(center.previousTrackCommand(), |_| Some(Button::Previous));
            self.bind(center.changePlaybackPositionCommand().into_super(), |event| {
                let seek = event.downcast_ref::<MPChangePlaybackPositionCommandEvent>()?;
                let seconds = seek.positionTime();
                seconds.is_finite().then_some(Button::Seek(seconds))
            });
        }
    }

    fn bind(
        &mut self,
        command: Retained<MPRemoteCommand>,
        button: impl Fn(&MPRemoteCommandEvent) -> Option<Button> + Send + Sync + 'static,
    ) {
        let buttons = self.buttons.clone();
        let waker = self.waker.clone();
        let handler = RcBlock::new(move |event: NonNull<MPRemoteCommandEvent>| {
            // SAFETY: MediaPlayer supplies a live event for the duration of this call.
            let Some(press) = button(unsafe { event.as_ref() }) else {
                return MPRemoteCommandHandlerStatus::CommandFailed;
            };
            if buttons.send(press).is_err() {
                return MPRemoteCommandHandlerStatus::NoActionableNowPlayingItem;
            }
            waker.wake();
            MPRemoteCommandHandlerStatus::Success
        });
        // SAFETY: the command copies the block, which owns its captures.
        unsafe {
            let target = command.addTargetWithHandler(&handler);
            command.setEnabled(true);
            self.targets.push((command, target));
        }
    }

    fn clear(&mut self) {
        if self.targets.is_empty() {
            return;
        }
        // SAFETY: each token is removed from the same command that returned it.
        unsafe {
            for (command, target) in self.targets.drain(..) {
                command.removeTarget(Some(&target));
            }
            let center = MPNowPlayingInfoCenter::defaultCenter();
            center.setPlaybackState(MPNowPlayingPlaybackState::Stopped);
            center.setNowPlayingInfo(None);
        }
    }

    // Only the current track holds a strong reference. A slow authenticated
    // request can't restore an old track's cover or hold up a pause or seek.
    fn fetch_cover(&self, client: Client, url: String) -> Arc<OnceLock<Vec<u8>>> {
        let pending = Arc::new(OnceLock::new());
        let result = Arc::downgrade(&pending);
        let waker = self.waker.clone();
        self.covers.spawn(move || {
            if result.strong_count() == 0 {
                return;
            }
            let bytes = client.bytes(&url).map(|(bytes, _)| bytes).unwrap_or_default();
            if let Some(result) = result.upgrade() {
                let _ = result.set(bytes);
                waker.wake();
            }
        });
        pending
    }

    pub(super) fn poll_artwork(&mut self) -> bool {
        let Some(bytes) = self.pending.as_ref().and_then(|pending| pending.get()) else {
            return false;
        };
        self.artwork = artwork(bytes);
        self.pending = None;
        self.artwork.is_some()
    }
}

impl Drop for Session {
    fn drop(&mut self) {
        self.clear();
    }
}

fn artwork(bytes: &[u8]) -> Option<Retained<MPMediaItemArtwork>> {
    if bytes.is_empty() {
        return None;
    }
    let image = NSImage::initWithData(NSImage::alloc(), &NSData::with_bytes(bytes))?;
    let size = image.size();
    if size.width <= 0.0 || size.height <= 0.0 {
        return None;
    }
    let request = RcBlock::new(move |_: NSSize| {
        NonNull::new(Retained::autorelease_return(image.clone())).expect("a retained image is non-null")
    });
    // SAFETY: the copied block owns the image and returns an autoreleased reference.
    Some(unsafe { MPMediaItemArtwork::initWithBoundsSize_requestHandler(MPMediaItemArtwork::alloc(), size, &request) })
}

fn metadata(
    track: &NowPlaying,
    shown: &Shown,
    artwork: Option<&MPMediaItemArtwork>,
    playback_date: &NSDate,
) -> Retained<NSMutableDictionary<NSString, AnyObject>> {
    let info = NSMutableDictionary::<NSString, AnyObject>::new();
    // SAFETY: these exported NSString constants are available on all supported Macs.
    unsafe {
        info.insert(MPNowPlayingInfoPropertyMediaType, &NSNumber::new_usize(MPNowPlayingInfoMediaType::Audio.0));
        info.insert(MPNowPlayingInfoPropertyExternalContentIdentifier, &NSString::from_str(&track.id));
        info.insert(MPMediaItemPropertyTitle, &NSString::from_str(&track.title));
        if let Some(artist) = &track.artist {
            info.insert(MPMediaItemPropertyArtist, &NSString::from_str(artist));
        }
        if let Some(album) = &track.album {
            info.insert(MPMediaItemPropertyAlbumTitle, &NSString::from_str(album));
        }
        if let Some(artwork) = artwork {
            info.insert(MPMediaItemPropertyArtwork, artwork);
        }
        if shown.duration_us > 0 {
            info.insert(
                MPMediaItemPropertyPlaybackDuration,
                &NSNumber::new_f64(shown.duration_us as f64 / 1_000_000.0),
            );
        }
        info.insert(
            MPNowPlayingInfoPropertyElapsedPlaybackTime,
            &NSNumber::new_f64(shown.position_us as f64 / 1_000_000.0),
        );
        // macOS extrapolates between updates and drops identical dictionaries.
        // The next loop's 0:00 needs a fresh date even when every other field matches.
        info.insert(MPNowPlayingInfoPropertyCurrentPlaybackDate, playback_date);
        // Buffering keeps the Pause command available but stops extrapolation.
        info.insert(MPNowPlayingInfoPropertyPlaybackRate, &NSNumber::new_f64(if shown.running { 1.0 } else { 0.0 }));
    }
    info
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn now_playing_uses_seconds_and_only_advances_with_audio() {
        let track = NowPlaying {
            id: "1".into(),
            title: "Song".into(),
            artist: Some("Artist".into()),
            album: None,
            artwork: String::new(),
        };
        let mut shown = Shown { position_us: 12_500_000, playing: true, ..Default::default() };
        let number = |info: &NSMutableDictionary<NSString, AnyObject>, key: &NSString| {
            info.objectForKey(key).unwrap().downcast::<NSNumber>().unwrap().as_f64()
        };
        // SAFETY: read MediaPlayer's constant keys without touching the shared session.
        unsafe {
            let waiting = metadata(&track, &shown, None, &NSDate::date());
            let text = |key| waiting.objectForKey(key).unwrap().downcast::<NSString>().unwrap().to_string();
            assert_eq!(text(MPMediaItemPropertyTitle), "Song");
            assert_eq!(text(MPMediaItemPropertyArtist), "Artist");
            assert!(waiting.objectForKey(MPMediaItemPropertyAlbumTitle).is_none());
            assert!(waiting.objectForKey(MPMediaItemPropertyArtwork).is_none());
            assert!(waiting.objectForKey(MPMediaItemPropertyPlaybackDuration).is_none());
            assert_eq!(number(&waiting, MPNowPlayingInfoPropertyPlaybackRate), 0.0);

            shown.running = true;
            shown.duration_us = 180_250_000;
            let playing = metadata(&track, &shown, None, &NSDate::date());
            assert_eq!(number(&playing, MPNowPlayingInfoPropertyElapsedPlaybackTime), 12.5);
            assert_eq!(number(&playing, MPMediaItemPropertyPlaybackDuration), 180.25);
            assert_eq!(number(&playing, MPNowPlayingInfoPropertyPlaybackRate), 1.0);
        }
    }

    #[test]
    fn successive_loops_publish_distinct_starts_for_the_same_track() {
        let track = NowPlaying {
            id: "1".into(),
            title: "Song".into(),
            artist: None,
            album: None,
            artwork: String::new(),
        };
        let shown = Shown { playing: true, running: true, duration_us: 152_000_000, ..Default::default() };
        let start = NSDate::dateWithTimeIntervalSinceReferenceDate(1_000.0);
        let first = metadata(&track, &shown, None, &start);
        let repeat = metadata(&track, &shown, None, &start.dateByAddingTimeInterval(152.0));
        assert!(!first.isEqualToDictionary(&repeat));
        // SAFETY: these are MediaPlayer's exported metadata keys.
        unsafe {
            let elapsed = repeat.objectForKey(MPNowPlayingInfoPropertyElapsedPlaybackTime).unwrap();
            assert_eq!(elapsed.downcast::<NSNumber>().unwrap().as_f64(), 0.0);
            let date = repeat.objectForKey(MPNowPlayingInfoPropertyCurrentPlaybackDate).unwrap();
            assert_eq!(date.downcast::<NSDate>().unwrap().timeIntervalSinceDate(&start), 152.0);
        }
    }

    #[test]
    fn cover_remains_available_to_later_artwork_requests() {
        let mut png = std::io::Cursor::new(Vec::new());
        image::RgbaImage::new(8, 8).write_to(&mut png, image::ImageFormat::Png).unwrap();
        let cover = artwork(&png.into_inner()).unwrap();
        // SAFETY: ask for the artwork's original size.
        let image = unsafe { cover.imageWithSize(cover.bounds().size) }.unwrap();
        assert_eq!(image.size(), NSSize::new(8.0, 8.0));
    }
}
