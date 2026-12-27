import { useEffect } from "react";
import {
  ActivityIndicator,
  Alert,
  FlatList,
  Platform,
  Pressable,
  StyleSheet,
  Switch,
  Text,
  View,
  type ListRenderItemInfo,
} from "react-native";
import { Stack, useRouter } from "expo-router";
import * as Haptics from "expo-haptics";
import { useIsMutating, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  api,
  canManageMusicRoot,
  errorMessage,
  libraryChanged,
  musicRootKey,
  musicRootName,
  musicRootRemoval,
  rescanKeptLines,
  rescanProgress,
  rootRemovalChangedLibrary,
  useAuth,
  watchSession,
  type MusicRoot,
  type RescanStatus,
} from "@music-library/core";
import { EmptyState, retryAction } from "../../../components/empty-state";
import { HeaderIconButton } from "../../../components/header-buttons";
import { Card } from "../../../components/primitives";
import { qk } from "../../../lib/query-keys";
import { followRescan, rescanStatusQuery } from "../../../lib/rescan-watch";
import { useTheme, type ThemeTokens } from "../../../theme/theme";

export default function AdminLibraryScreen() {
  const theme = useTheme();
  const router = useRouter();
  const queryClient = useQueryClient();

  const rootsQuery = useQuery({
    queryKey: qk.adminMusicRoots,
    queryFn: ({ signal }) => api.listMusicRoots({ signal }),
  });

  const rescanQuery = useQuery(rescanStatusQuery);

  // A scan already running when the screen opens (started earlier, or from
  // another client) gets watched to completion too. The watcher's polling is
  // also what keeps the progress below live.
  const rescanRunning = rescanQuery.data?.running === true;
  useEffect(() => {
    if (rescanRunning) followRescan(queryClient);
  }, [queryClient, rescanRunning]);

  const startRescan = useMutation({
    mutationFn: () => api.startRescan(),
    onSuccess: () => followRescan(queryClient),
    onError: (error) =>
      Alert.alert("Couldn't start rescan", errorMessage(error, "Please try again.")),
  });

  const toggleEnabled = useMutation({
    mutationFn: ({ id, enabled }: { id: string; enabled: boolean }) =>
      api.setMusicRootEnabled(id, enabled),
    onSuccess: () =>
      void queryClient.invalidateQueries({
        queryKey: qk.adminMusicRoots,
      }),
    onError: (error) =>
      Alert.alert("Couldn't update music root", errorMessage(error, "Please try again.")),
  });

  const renderItem = ({ item }: ListRenderItemInfo<MusicRoot>) => (
    <RootCard
      root={item}
      theme={theme}
      onToggle={(enabled) => toggleEnabled.mutate({ id: item.id, enabled })}
    />
  );

  const status = rescanQuery.data;

  return (
    <>
      <Stack.Screen
        options={{
          headerRight: () => (
            <HeaderIconButton
              icon="plus"
              label="Add music root"
              onPress={() => {
                void Haptics.selectionAsync();
                router.push("/(tabs)/(settings)/admin-add-root");
              }}
            />
          ),
        }}
      />
      <FlatList
        data={rootsQuery.data ?? []}
        renderItem={renderItem}
        keyExtractor={musicRootKey}
        contentInsetAdjustmentBehavior="automatic"
        style={{ backgroundColor: theme.color.bg }}
        contentContainerStyle={{
          padding: theme.space.lg,
          gap: theme.space.md,
          paddingBottom: theme.space.xl * 2,
        }}
        ItemSeparatorComponent={() => (
          <View style={{ height: theme.space.md }} />
        )}
        ListHeaderComponent={
          <RescanHeader
            status={status}
            theme={theme}
            pending={startRescan.isPending}
            onStart={() => {
              void Haptics.impactAsync(Haptics.ImpactFeedbackStyle.Medium);
              startRescan.mutate();
            }}
          />
        }
        ListEmptyComponent={
          rootsQuery.isLoading ? (
            <EmptyState loading />
          ) : rootsQuery.isError ? (
            <EmptyState
              selectable
              message="Couldn't load music roots"
              action={retryAction(rootsQuery)}
            />
          ) : (
            <EmptyState
              selectable
              message="No music roots yet. Tap + to add one."
            />
          )
        }
      />
    </>
  );
}

function RescanHeader({
  status,
  theme,
  pending,
  onStart,
}: {
  status: RescanStatus | undefined;
  theme: ThemeTokens;
  pending: boolean;
  onStart: () => void;
}) {
  const progress = rescanProgress(status);
  return (
    <Card
      style={{
        padding: theme.space.md,
        gap: 8,
        marginBottom: theme.space.md,
      }}
    >
      <View style={styles.rowSpaceBetween}>
        <Text
          style={{ color: theme.color.fg, fontSize: 15, fontWeight: "600" }}
        >
          Rescan
        </Text>
        {progress ? (
          <ActivityIndicator color={theme.color.fgMuted} />
        ) : (
          <Pressable
            onPress={onStart}
            disabled={pending}
            style={({ pressed }) => ({
              paddingVertical: 6,
              paddingHorizontal: 12,
              backgroundColor: theme.color.accent,
              borderRadius: 6,
              opacity: pressed || pending ? 0.8 : 1,
              borderCurve: "continuous",
            })}
          >
            <Text
              style={{ color: theme.color.onAccent, fontSize: 13, fontWeight: "600" }}
            >
              Start
            </Text>
          </Pressable>
        )}
      </View>
      {progress ? (
        <Text
          selectable
          style={{ color: theme.color.fgMuted, fontSize: 12, fontVariant: ["tabular-nums"] }}
        >
          {progress.detail}
        </Text>
      ) : (
        <Text style={{ color: theme.color.fgMuted, fontSize: 12 }}>
          Scan all enabled roots for new or changed tracks
        </Text>
      )}
      {rescanKeptLines(status).map((line) => (
        <Text key={line} selectable style={{ color: theme.color.fgMuted, fontSize: 12 }}>
          {line}
        </Text>
      ))}
    </Card>
  );
}

function useRootRemoval(root: MusicRoot) {
  const { me } = useAuth();
  const queryClient = useQueryClient();
  const mutationKey = qk.adminRemoveMusicRoot(me?.id, root.id);
  // A removal can outlive this row or screen, and other roots can be removed in parallel.
  const removing = useIsMutating({ mutationKey }) > 0;
  const isRemoving = () => queryClient.isMutating({ mutationKey }) > 0;
  const deleteRoot = useMutation({
    mutationKey,
    mutationFn: ({ purge, isCurrent }: { purge: boolean; isCurrent: () => boolean }) => {
      if (!isCurrent()) throw new Error("The session has ended");
      return api.deleteMusicRoot(root.id, { purge });
    },
    onSuccess: (result, { purge, isCurrent }) => {
      if (!isCurrent()) return;
      queryClient.setQueryData<MusicRoot[]>(qk.adminMusicRoots, (roots) =>
        roots?.filter(({ id }) => id !== root.id),
      );
      void queryClient.invalidateQueries({
        queryKey: qk.adminMusicRoots,
      });
      if (
        rootRemovalChangedLibrary({
          purged: purge,
          deletedTracks: result?.deleted_tracks,
        })
      ) {
        libraryChanged.emit();
      }
    },
    onError: (error, { isCurrent }) => {
      if (!isCurrent()) return;
      Alert.alert("Couldn't remove music root", errorMessage(error, "Please try again."));
    },
  });

  const onDelete = () => {
    if (isRemoving()) return;
    const sessionEnded = watchSession();
    const remove = (purge: boolean) => {
      // A second confirmation can arrive before the disabled row renders.
      if (sessionEnded() || isRemoving()) return;
      // Switching accounts clears the mutation cache, but an in-flight request can still settle.
      deleteRoot.mutate({ purge, isCurrent: () => !sessionEnded() && isRemoving() });
    };
    const title = `Remove "${musicRootName(root)}"?`;
    const { canPurge, coveredBy } = musicRootRemoval(root);
    if (!canPurge) {
      Alert.alert(
        title,
        `It's inside ${coveredBy}, which is still watched, so its tracks stay in your library.`,
        [
          { text: "Cancel", style: "cancel" },
          {
            text: "Remove",
            style: "destructive",
            onPress: () => remove(false),
          },
        ],
      );
      return;
    }
    Alert.alert(
      title,
      "You can remove just the root, or also purge tracks that came from it.",
      [
        { text: "Cancel", style: "cancel" },
        {
          text: "Keep tracks",
          onPress: () => remove(false),
        },
        {
          text: "Remove and purge",
          style: "destructive",
          onPress: () => remove(true),
        },
      ],
    );
  };

  return { removing, onDelete };
}

function RootCard({
  root,
  theme,
  onToggle,
}: {
  root: MusicRoot;
  theme: ThemeTokens;
  onToggle: (enabled: boolean) => void;
}) {
  const { removing, onDelete } = useRootRemoval(root);
  const name = musicRootName(root);
  // The primary root (MUSIC_PATH) is always watched and has no id to act on.
  const manageable = canManageMusicRoot(root);
  return (
    <Card
      style={{
        padding: theme.space.md,
        gap: 8,
        opacity: root.exists ? 1 : 0.6,
      }}
    >
      <View style={styles.rowSpaceBetween}>
        <Text
          style={{ color: theme.color.fg, fontSize: 15, fontWeight: "600" }}
          numberOfLines={1}
        >
          {name}
        </Text>
        {manageable ? (
          <Switch
            value={root.enabled}
            disabled={removing}
            onValueChange={onToggle}
            accessibilityLabel={`Watch ${name}`}
            trackColor={{ true: theme.color.accent, false: theme.color.bgElev2 }}
          />
        ) : null}
      </View>
      <Text
        style={{
          color: theme.color.fgMuted,
          fontSize: 12,
          fontFamily: Platform.select({ ios: "Menlo", default: "monospace" }),
        }}
        numberOfLines={2}
        selectable
      >
        {root.path}
      </Text>
      <View style={styles.rowSpaceBetween}>
        <Text style={{ color: theme.color.fgMuted, fontSize: 12 }}>
          {root.primary ? "Always watched · " : ""}
          {root.exists ? "Available" : "Missing"}
        </Text>
        {manageable ? (
          <Pressable
            onPress={onDelete}
            disabled={removing}
            accessibilityRole="button"
            accessibilityState={{ busy: removing, disabled: removing }}
            accessibilityLabel={removing ? `Removing ${name}` : `Remove ${name}`}
            style={({ pressed }) => ({
              paddingVertical: 4,
              opacity: pressed ? 0.6 : 1,
            })}
          >
            <Text style={{ color: removing ? theme.color.fgMuted : theme.color.danger, fontSize: 13 }}>
              {removing ? "Removing…" : "Remove"}
            </Text>
          </Pressable>
        ) : null}
      </View>
    </Card>
  );
}

const styles = StyleSheet.create({
  rowSpaceBetween: {
    flexDirection: "row",
    justifyContent: "space-between",
    alignItems: "center",
  },
});
