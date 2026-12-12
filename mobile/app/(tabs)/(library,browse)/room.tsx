import { useState } from "react";
import { ScrollView, Text, View } from "react-native";
import * as Clipboard from "expo-clipboard";
import { PrimaryButton, SecondaryButton } from "../../../components/buttons";
import { useBottomDockInset } from "../../../components/dock/dock-context";
import { FormField, FormTextInput } from "../../../components/form-field";
import { useRoom } from "../../../context/player";
import { useTheme } from "../../../theme/theme";

export default function RoomScreen() {
  const { color, space } = useTheme();
  const inset = useBottomDockInset();
  const room = useRoom();
  const [code, setCode] = useState("");
  const [copied, setCopied] = useState("");
  const host = room.role === "host";
  const busy = room.status !== "connected" || !room.hostOnline;
  const status = room.status === "connecting" ? "Connecting…"
    : room.status === "reconnecting" ? "Reconnecting…"
    : !room.hostOnline ? "Waiting for the host to reconnect…"
    : room.pausedLocally ? "Paused on this device"
    : `${host ? "Hosting" : "Listening together"} · ${room.count} ${room.count === 1 ? "person" : "people"}`;
  const detail = { fontSize: 16, lineHeight: 23, color: color.fgMuted };
  const join = () => room.join(code);

  return (
    <ScrollView
      contentInsetAdjustmentBehavior="automatic"
      keyboardShouldPersistTaps="handled"
      style={{ flex: 1, backgroundColor: color.bg }}
      contentContainerStyle={{ padding: space.lg, paddingBottom: inset + space.lg, gap: space.lg }}
    >
      {room.role ? (
        <>
          <Text accessibilityLiveRegion="polite" style={{ fontSize: 20, fontWeight: "600", color: color.fg }}>
            {status}
          </Text>
          {host && !!room.code && (
            <>
              <Text style={detail}>Share this code with people on your server. Use the player as usual. Personal uploads stay private.</Text>
              <View style={{ alignItems: "center" }}>
                <Text selectable style={{ color: color.fg, fontSize: 30, letterSpacing: 3, fontWeight: "600" }}>{room.code}</Text>
              </View>
              <PrimaryButton
                label={copied === room.code ? "Copied" : "Copy code"}
                onPress={() => {
                  void Clipboard.setStringAsync(room.code).then((ok) => setCopied(ok ? room.code : "")).catch(() => setCopied(""));
                }}
              />
            </>
          )}
          {!host && !busy && (
            <>
              <Text style={detail}>The host controls playback. You can pause on this device and catch up when you’re ready.</Text>
              <PrimaryButton label="Catch up" onPress={room.resync} />
            </>
          )}
          <SecondaryButton label={room.status === "connecting" ? "Cancel" : host && room.status === "reconnecting" ? "Stop reconnecting" : host ? "End room" : "Leave room"} onPress={room.leave} destructive />
        </>
      ) : (
        <>
          <Text style={detail}>Play music together on this server. The host chooses each song and controls playback.</Text>
          <PrimaryButton label="Start a room" onPress={room.create} />
          <FormField label="Room code">
            <FormTextInput
              value={code}
              onChangeText={(text) => setCode(text.toUpperCase())}
              autoCorrect={false}
              autoCapitalize="characters"
              placeholder="8 characters"
              accessibilityLabel="Room code"
              maxLength={12}
              returnKeyType="join"
              onSubmitEditing={join}
            />
          </FormField>
          <SecondaryButton label="Join room" onPress={join} disabled={!code.trim()} />
        </>
      )}
      {!!room.error && <Text accessibilityRole="alert" style={detail}>{room.error}</Text>}
    </ScrollView>
  );
}
