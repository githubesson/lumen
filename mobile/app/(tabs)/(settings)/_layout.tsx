import { Stack } from "expo-router";
import { stackScreenOptions } from "../../../theme/stack-options";

export default function SettingsStackLayout() {
  return (
    <Stack screenOptions={stackScreenOptions}>
      <Stack.Screen name="index" options={{ title: "Settings" }} />
      <Stack.Screen
        name="replay"
        options={{ headerLargeTitle: false, title: "Replay" }}
      />
      <Stack.Screen
        name="downloads"
        options={{ headerLargeTitle: false, title: "Downloads" }}
      />
      <Stack.Screen
        name="download-log"
        options={{ headerLargeTitle: false, title: "Download log" }}
      />
      <Stack.Screen
        name="albums/[id]"
        options={{ headerLargeTitle: false, title: "" }}
      />
      <Stack.Screen
        name="tidal-albums/[id]"
        options={{ headerLargeTitle: false, title: "" }}
      />
      <Stack.Screen
        name="artists/[id]"
        options={{ headerLargeTitle: false, title: "" }}
      />
      <Stack.Screen
        name="admin-invites"
        options={{ headerLargeTitle: false, title: "Invitations" }}
      />
      <Stack.Screen
        name="admin-library"
        options={{ headerLargeTitle: false, title: "Library" }}
      />
      <Stack.Screen
        name="admin-tidal"
        options={{ headerLargeTitle: false, title: "TIDAL" }}
      />
      <Stack.Screen
        name="admin-new-invite"
        options={{
          headerLargeTitle: false,
          title: "New invitation",
        }}
      />
      <Stack.Screen
        name="admin-add-root"
        options={{
          headerLargeTitle: false,
          title: "Add music root",
        }}
      />
      <Stack.Screen name="radio/[id]" options={{ title: "Song radio", headerLargeTitle: false }} />
      <Stack.Screen
        name="track/[id]"
        options={{ headerLargeTitle: false, title: "Track info" }}
      />
      <Stack.Screen
        name="track/edit"
        options={{ headerLargeTitle: false, title: "Edit track" }}
      />
      <Stack.Screen
        name="tidal-artists/[id]"
        options={{ headerLargeTitle: false, title: "" }}
      />
      <Stack.Screen
        name="albums/edit"
        options={{ headerLargeTitle: false, title: "Edit album" }}
      />
    </Stack>
  );
}
