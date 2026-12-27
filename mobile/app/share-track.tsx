import {
  normalizeSnippetSelection,
  shareClipName,
  snippetWindow,
} from "@music-library/core/share-snippet";
import { useCallback, useRef, useState, useSyncExternalStore } from "react";
import {
  ActivityIndicator,
  Alert,
  ScrollView,
  StyleSheet,
  Text,
  View,
  Share as NativeShare,
  type TextStyle,
} from "react-native";
import { takeResponseFile } from "../lib/form-fetch";
import { writeResponse } from "../lib/media-files";
import { downloadStore } from "../lib/downloads/download-store";
import { useIsOffline } from "../lib/offline-mode";
import * as Clipboard from "expo-clipboard";
import Constants from "expo-constants";
import { Directory, File, Paths } from "expo-file-system";
import * as Haptics from "expo-haptics";
import * as ImagePicker from "expo-image-picker";
import { Stack, useLocalSearchParams, useRouter } from "expo-router";
import { useMutation, useQuery } from "@tanstack/react-query";
import RNShare, { Social } from "react-native-share";
import { captureRef, releaseCapture } from "react-native-view-shot";
import {
  DEFAULT_SHARE_SNIPPET_DURATION_SEC,
  api,
  createTrackStoryBackgroundVideo,
  errorMessage,
  getPublicTrackShare,
  parseTrackShareUrl,
  trackSharePreviewVideoUrl,
  useShareLinkSession,
  type PublicTrackShare,
  type StoryBackgroundCrop,
} from "@music-library/core";
import { ShareActionButton } from "../components/share/share-action-button";
import { ShareLinkBox } from "../components/share/share-link-box";
import { SnippetPreview } from "../components/share/snippet-preview";
import { StoryBackgroundCropEditor } from "../components/share/story-background-crop-editor";
import {
  initialStoryCrop,
  type PickedStoryBackground,
} from "../components/share/story-crop";
import { StoryShareMenuButton } from "../components/share/story-share-menu-button";
import {
  STORY_STICKER_CAPTURE_SCALE,
  STORY_STICKER_WIDTH,
  StoryStickerCapture,
  getStoryStickerHeight,
} from "../components/share/story-sticker-capture";
import { TrackHeader } from "../components/share/track-header";
import { qk } from "../lib/query-keys";
import { useTheme } from "../theme/theme";
import { isShareDismissal } from "../lib/share-dismissal";

/** How long to wait for the offscreen sticker (cover image) before capturing anyway. */
const STORY_RENDER_TIMEOUT_MS = 1800;

const expoExtra = Constants.expoConfig?.extra as
  | { instagramAppId?: string; facebookAppId?: string }
  | undefined;
const instagramAppId =
  process.env.EXPO_PUBLIC_INSTAGRAM_APP_ID ??
  expoExtra?.instagramAppId ??
  expoExtra?.facebookAppId ??
  "";

export default function ShareTrackScreen() {
  const theme = useTheme();
  const router = useRouter();
  const { trackId } = useLocalSearchParams<{ trackId?: string }>();
  const [startSec, setStartSec] = useState(0);
  const [selectedDurationSec, setSelectedDurationSec] = useState(
    DEFAULT_SHARE_SNIPPET_DURATION_SEC,
  );
  const [picked, setPicked] = useState(false);
  const {
    shareUrl,
    ensureUrl: ensureShareUrl,
    invalidate: invalidateShareUrl,
  } = useShareLinkSession();
  const [storyBusy, setStoryBusy] = useState(false);
  const [videoBusy, setVideoBusy] = useState(false);
  const [stickerShare, setStickerShare] = useState<PublicTrackShare | null>(null);
  const [customBackground, setCustomBackground] =
    useState<PickedStoryBackground | null>(null);
  const [customCrop, setCustomCrop] = useState<StoryBackgroundCrop | null>(null);
  const stickerRef = useRef<View>(null);
  const stickerReadyRef = useRef<(() => void) | null>(null);
  const offline = useIsOffline({ waitForSession: true });

  const trackQuery = useQuery({
    queryKey: qk.shareTrack(trackId),
    queryFn: ({ signal }) => {
      if (!trackId) throw new Error("Missing track id.");
      return api.getTrack(trackId, { signal });
    },
    enabled: !!trackId,
  });

  // The downloaded snapshot is sufficient to choose and preview a clip.
  // Never send a request just to display a downloaded song offline.
  const snapshot = () => trackId ? downloadStore.trackFor(trackId) : undefined;
  const downloaded = useSyncExternalStore(downloadStore.subscribe, snapshot, snapshot);
  const track = trackQuery.data ?? (offline ? downloaded : undefined);
  const durationSec = track ? Math.max(0, track.duration_ms / 1000) : 0;
  const {
    maxDurationSec: maxSnippetDurationSec,
    minDurationSec: minSnippetDurationSec,
    effectiveDurationSec: effectivePreviewSec,
    maxStartSec,
    endSec,
    displayDurationSec: displayPreviewSec,
  } = snippetWindow(durationSec, selectedDurationSec, startSec);

  // The session mints once per window and drops the link when the window
  // moves; the mutation adds the busy state and the failure alert.
  const generateMutation = useMutation({
    mutationFn: async () => {
      if (!trackId) throw new Error("Missing track id.");
      return await ensureShareUrl(trackId, startSec, effectivePreviewSec);
    },
    onError: (error) => {
      Alert.alert(
        "Couldn't create share link",
        errorMessage(error, "Please try again."),
      );
    },
  });

  const onWindowChange = useCallback(
    (nextStartSec: number, nextDurationSec: number) => {
      const { startSec: nextStart, durationSec: nextDuration } = normalizeSnippetSelection(
        durationSec, nextStartSec, nextDurationSec,
      );
      setSelectedDurationSec(nextDuration);
      setStartSec(nextStart);
      setPicked(true);
      invalidateShareUrl();
    },
    [durationSec, invalidateShareUrl],
  );

  const { mutateAsync: generateShareUrl } = generateMutation;
  const getShareUrl = useCallback(async () => {
    if (shareUrl) return shareUrl;
    // The mutation already reports link errors. Stop the requested action
    // before it can report the same error as a clipboard or share failure.
    return generateShareUrl().catch(() => null);
  }, [generateShareUrl, shareUrl]);

  const markStickerReady = useCallback(() => {
    const resolve = stickerReadyRef.current;
    stickerReadyRef.current = null;
    resolve?.();
  }, []);

  const renderStorySticker = useCallback(async (publicShare: PublicTrackShare) => {
    setStickerShare(publicShare);
    // Wait until the offscreen sticker's cover has loaded (markStickerReady),
    // the timeout fires, or there is no cover to wait for — whichever is first.
    await new Promise<void>((resolve) => {
      let done = false;
      let timeout: ReturnType<typeof setTimeout> | null = null;
      const finish = () => {
        if (done) return;
        done = true;
        if (timeout) clearTimeout(timeout);
        stickerReadyRef.current = null;
        resolve();
      };

      stickerReadyRef.current = finish;
      timeout = setTimeout(finish, STORY_RENDER_TIMEOUT_MS);
      requestAnimationFrame(() => {
        requestAnimationFrame(() => {
          if (!publicShare.cover_url) finish();
        });
      });
    });

    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    if (!stickerRef.current) {
      throw new Error("Story sticker was not ready.");
    }
    try {
      return await captureRef(stickerRef, {
        format: "png",
        quality: 1,
        result: "tmpfile",
        width: STORY_STICKER_WIDTH * STORY_STICKER_CAPTURE_SCALE,
        height:
          getStoryStickerHeight(publicShare.title) * STORY_STICKER_CAPTURE_SCALE,
      });
    } finally {
      setStickerShare(null);
    }
  }, []);

  const pickCustomBackground = useCallback(async () => {
    let result: ImagePicker.ImagePickerResult;
    try {
      result = await ImagePicker.launchImageLibraryAsync({
        mediaTypes: ["images"],
        quality: 0.92,
      });
    } catch {
      Alert.alert("Couldn't open photos", "Please try again.");
      return;
    }
    if (result.canceled || result.assets.length === 0) return;
    const asset = result.assets[0];
    const next = {
      uri: asset.uri,
      name: asset.fileName ?? "story-background.jpg",
      type: asset.mimeType ?? "image/jpeg",
      width: Math.max(1, asset.width || 1),
      height: Math.max(1, asset.height || 1),
    };
    setCustomBackground(next);
    setCustomCrop(initialStoryCrop(next.width, next.height));
    void Haptics.selectionAsync();
  }, []);

  const clearCustomBackground = useCallback(() => {
    setCustomBackground(null);
    setCustomCrop(null);
  }, []);

  const prepareStoryPayload = useCallback(async (mode: StoryBackgroundMode) => {
    if (!instagramAppId) {
      throw new Error(
        "Instagram sharing needs EXPO_PUBLIC_INSTAGRAM_APP_ID or expo.extra.instagramAppId.",
      );
    }

    const url = await getShareUrl();
    if (!url) return null;
    const shareRef = parseTrackShareUrl(url);
    if (!shareRef) {
      throw new Error("Couldn't read the generated share link.");
    }

    const publicShare = await getPublicTrackShare(
      shareRef.trackId,
      shareRef.startSec,
      shareRef.sig,
      shareRef.durationSec,
    );

    const hasSplitStory = Boolean(publicShare.story_background_url);
    const storyUrl =
      publicShare.story_background_url ??
      publicShare.story_url ??
      publicShare.preview_url;
    if (!storyUrl) {
      throw new Error("The backend did not return a story video URL.");
    }

    const mediaDir = ensureStoryCacheDir();
    let videoFile: File;
    if (mode === "custom-image") {
      if (!customBackground || !customCrop) {
        throw new Error("Choose a photo first.");
      }
      const response = await createTrackStoryBackgroundVideo(
        publicShare.track_id,
        publicShare.start_sec,
        {
          uri: customBackground.uri,
          name: customBackground.name,
          type: customBackground.type,
        },
        customCrop,
        publicShare.preview_duration_sec,
      );
      videoFile = await responseToFile(
        response,
        new File(
          mediaDir,
          `${publicShare.track_id}-${publicShare.start_sec}-${publicShare.preview_duration_sec}s-custom-story.mp4`,
        ),
      );
    } else {
      videoFile = await downloadToFile(
        storyUrl,
        new File(
          mediaDir,
          `${publicShare.track_id}-${publicShare.start_sec}-${publicShare.preview_duration_sec}s-story.mp4`,
        ),
      );
    }
    const stickerUri = hasSplitStory
      ? await renderStorySticker(publicShare)
      : undefined;

    return {
      publicShare,
      videoUri: videoFile.uri,
      stickerUri,
    };
  }, [customBackground, customCrop, getShareUrl, renderStorySticker]);

  const copyLink = useCallback(async () => {
    if (!picked) return;
    const url = await getShareUrl();
    if (!url) return;
    const copied = await Clipboard.setStringAsync(url).catch(() => false);
    if (!copied) {
      Alert.alert("Couldn't copy link", "Please try again.");
      return;
    }
    void Haptics.notificationAsync(Haptics.NotificationFeedbackType.Success);
    Alert.alert("Copied", "Share link copied to clipboard.");
  }, [getShareUrl, picked]);

  const shareLink = useCallback(async () => {
    if (!picked) return;
    const url = await getShareUrl();
    if (!url) return;
    try {
      const title = track?.title ?? "Shared track";
      const { action } = await NativeShare.share({
        title,
        message: `${title}\n${url}`,
        url,
      });
      if (action !== NativeShare.sharedAction) return;
      void Haptics.notificationAsync(Haptics.NotificationFeedbackType.Success);
    } catch (error) {
      if (isShareDismissal(error)) return;
      Alert.alert("Couldn't share link", "Please try again.");
    }
  }, [getShareUrl, picked, track]);

  // Downloads the snippet's generated preview video (the MP4 chat apps embed)
  // and hands it to the share sheet, whose "Save video" puts it in Photos.
  const saveVideo = useCallback(async () => {
    if (!picked || videoBusy) return;
    const url = await getShareUrl();
    if (!url) return;
    setVideoBusy(true);
    try {
      const shareRef = parseTrackShareUrl(url);
      if (!shareRef) throw new Error("Couldn't read the generated share link.");
      const name = shareClipName(track);
      const dir = new Directory(Paths.cache, "share-videos");
      dir.create({ idempotent: true, intermediates: true });
      const file = await downloadToFile(
        trackSharePreviewVideoUrl(shareRef),
        new File(dir, `${name}.mp4`),
      );
      const { success } = await RNShare.open({
        url: file.uri,
        type: "video/mp4",
        filename: name,
        failOnCancel: false,
      });
      if (!success) return;
      void Haptics.notificationAsync(Haptics.NotificationFeedbackType.Success);
    } catch (error) {
      if (isShareDismissal(error)) return;
      Alert.alert(
        "Couldn't save video",
        error instanceof Error ? error.message : "Please try again.",
      );
    } finally {
      setVideoBusy(false);
    }
  }, [getShareUrl, picked, track, videoBusy]);

  const shareInstagramStory = useCallback(async (mode: StoryBackgroundMode) => {
    if (!picked || storyBusy) return;
    if (mode === "custom-image" && (!customBackground || !customCrop)) {
      await pickCustomBackground();
      return;
    }
    setStoryBusy(true);
    let sticker: string | undefined;
    try {
      const payload = await prepareStoryPayload(mode);
      if (!payload) return;
      const { publicShare, videoUri, stickerUri } = payload;
      sticker = stickerUri;
      await RNShare.shareSingle({
        appId: instagramAppId,
        attributionURL: publicShare.canonical_url,
        backgroundVideo: videoUri,
        stickerImage: stickerUri,
        linkText: "Listen on Lumen",
        linkUrl: publicShare.canonical_url,
        social: Social.InstagramStories,
      });
      void Haptics.notificationAsync(Haptics.NotificationFeedbackType.Success);
    } catch (error) {
      if (isShareDismissal(error)) return;
      Alert.alert(
        "Couldn't open Instagram Story",
        error instanceof Error ? error.message : "Please try sharing the link instead.",
      );
    } finally {
      if (sticker) releaseCapture(sticker);
      setStoryBusy(false);
    }
  }, [
    customBackground,
    customCrop,
    pickCustomBackground,
    prepareStoryPayload,
    picked,
    storyBusy,
  ]);

  const close = useCallback(() => {
    void Haptics.selectionAsync();
    router.back();
  }, [router]);

  const busy = generateMutation.isPending;
  const canShare = Boolean(
    track && picked && !offline && !busy && !storyBusy && !videoBusy,
  );

  return (
    <>
      <ScrollView
        contentInsetAdjustmentBehavior="automatic"
        bounces={false}
        alwaysBounceVertical={false}
        alwaysBounceHorizontal={false}
        overScrollMode="never"
        style={[styles.noDragPage, { flex: 1, backgroundColor: theme.color.bg }]}
        contentContainerStyle={{
          paddingHorizontal: theme.space.lg,
          paddingTop: theme.space.lg,
          paddingBottom: theme.space.xl,
          gap: theme.space.lg,
        }}
      >
        {!track && trackQuery.isLoading ? (
          <View style={styles.center}>
            <ActivityIndicator color={theme.color.fgMuted} />
          </View>
        ) : !track ? (
          <View style={styles.center}>
            <Text style={{ color: theme.color.fgMuted }}>
              Couldn&apos;t load track
            </Text>
          </View>
        ) : (
          <>
            <TrackHeader track={track} />

            <SnippetPreview
              key={track.id}
              trackId={track.id}
              durationSec={durationSec}
              startSec={startSec}
              endSec={endSec}
              maxStartSec={maxStartSec}
              displayDurationSec={displayPreviewSec}
              minSnippetDurationSec={minSnippetDurationSec}
              maxSnippetDurationSec={maxSnippetDurationSec}
              picked={picked}
              onWindowChange={onWindowChange}
            />

            {customBackground && customCrop ? (
              <StoryBackgroundCropEditor
                image={customBackground}
                crop={customCrop}
                disabled={storyBusy}
                onChangeCrop={setCustomCrop}
                onPickPhoto={pickCustomBackground}
                onReset={clearCustomBackground}
              />
            ) : null}

            {shareUrl ? <ShareLinkBox url={shareUrl} /> : null}

            <View style={{ gap: theme.space.sm }}>
              <StoryShareMenuButton
                disabled={!canShare}
                loading={storyBusy}
                hasCustomBackground={Boolean(customBackground)}
                onGenerated={() => void shareInstagramStory("generated-colors")}
                onCustom={() => void shareInstagramStory("custom-image")}
                onPickCustom={() => void pickCustomBackground()}
              />
              <ShareActionButton
                label={busy ? "Generating…" : "Share link"}
                icon="square.and.arrow.up"
                disabled={!canShare}
                loading={busy}
                onPress={() => void shareLink()}
              />
              <ShareActionButton
                label={videoBusy ? "Preparing video…" : "Save video"}
                icon="square.and.arrow.down"
                disabled={!canShare}
                loading={videoBusy}
                onPress={() => void saveVideo()}
              />
              <ShareActionButton
                label="Copy link"
                icon="doc.on.doc"
                disabled={!canShare}
                onPress={() => void copyLink()}
              />
            </View>
          </>
        )}
      </ScrollView>

      <Stack.Screen.Title>Share track</Stack.Screen.Title>
      <Stack.Toolbar placement="left">
        <Stack.Toolbar.Button
          icon="xmark"
          accessibilityLabel="Close"
          onPress={close}
          separateBackground
        />
      </Stack.Toolbar>
      <StoryStickerCapture
        ref={stickerRef}
        share={stickerShare}
        onCoverLoadEnd={markStickerReady}
      />
    </>
  );
}

type StoryBackgroundMode = "generated-colors" | "custom-image";

function ensureStoryCacheDir() {
  const dir = new Directory(Paths.cache, "instagram-stories");
  dir.create({ idempotent: true, intermediates: true });
  return dir;
}

async function downloadToFile(url: string, destination: File) {
  return await File.downloadFileAsync(url, destination, { idempotent: true });
}

async function responseToFile(response: Response, destination: File) {
  const contentType = response.headers.get("content-type") ?? "";
  if (!contentType.includes("video/mp4")) {
    const message = await response.text().catch(() => "");
    throw new Error(message.trim() || "The backend did not return a story video.");
  }
  const uri = takeResponseFile(response);
  if (!uri) return writeResponse(response, destination);
  const temp = new File(uri);
  await temp.move(destination, { overwrite: true });
  return destination;
}


const styles = StyleSheet.create({
  // RN 0.86 moved `userSelect` to TextStyle; it still reaches the DOM on web,
  // where it stops text selection from hijacking drags.
  noDragPage: {
    userSelect: "none",
  } as TextStyle,
  center: {
    minHeight: 240,
    alignItems: "center",
    justifyContent: "center",
  },
});
