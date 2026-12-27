import { useState } from "react";
import { Modal, Pressable, StyleSheet, Text, View } from "react-native";
import { SymbolView } from "expo-symbols";
import * as Haptics from "expo-haptics";
import { useSafeAreaInsets } from "react-native-safe-area-context";
import {
  playbackDeviceButtonLabel,
  playbackDeviceKind,
  playbackDeviceStatus,
  remoteCommandError,
  type PlaybackDeviceKind,
} from "@music-library/core";
import { useRemotePlayback } from "../context/player";
import { LOCAL_DEVICE_LABEL, LOCAL_DEVICE_NAME } from "../lib/device-name";
import { useTheme } from "../theme/theme";
import { AdaptiveGlass } from "./adaptive-glass";
import {
  getOptionalSwiftUI,
  swiftAccessibilityLabel,
  swiftButtonStyle,
  swiftControlSize,
  swiftDisabled,
  swiftFrame,
  swiftLabelStyle,
} from "./optional-swift-ui";

const BUTTON_SIZE = 44;
const BUTTON_FRAME = { width: BUTTON_SIZE, height: BUTTON_SIZE };

export function PlaybackDeviceButton() {
  const theme = useTheme();
  const insets = useSafeAreaInsets();
  const {
    connected,
    remoteDevices,
    targetDeviceId,
    targetDevice,
    commandPending,
    lastCommandResult,
    selectTarget,
  } = useRemotePlayback();
  const [open, setOpen] = useState(false);
  const commandError = remoteCommandError(lastCommandResult);
  const accessibilityLabel = playbackDeviceButtonLabel(targetDevice);
  const localIcon = DEVICE_SYMBOLS[playbackDeviceKind(LOCAL_DEVICE_NAME)];
  const glyph = (
    <TriggerGlyph
      targetSelected={!!targetDevice}
      commandPending={commandPending}
      commandError={!!commandError}
    />
  );

  const swiftUI = getOptionalSwiftUI();

  if (swiftUI) {
    const { Button, Divider, Host, Menu, RNHostView, Section } = swiftUI;

    return (
      <Host colorScheme={theme.scheme} style={BUTTON_FRAME}>
        <Menu
          label={
            <RNHostView matchContents>
              <AdaptiveGlass interactive style={styles.glass}>
                <View style={styles.trigger}>{glyph}</View>
              </AdaptiveGlass>
            </RNHostView>
          }
          modifiers={[
            swiftAccessibilityLabel(accessibilityLabel),
            swiftButtonStyle("plain"),
            swiftControlSize("small"),
            swiftLabelStyle("iconOnly"),
            swiftFrame(BUTTON_FRAME),
          ]}
        >
          <Section title={connected ? "Playback device" : "Reconnecting…"}>
            <Button
              label={LOCAL_DEVICE_LABEL}
              systemImage={targetDeviceId ? localIcon : "checkmark"}
              onPress={() => {
                void Haptics.selectionAsync();
                selectTarget(null);
              }}
            />
            {remoteDevices.map((device) => (
              <Button
                key={device.deviceId}
                label={device.deviceName}
                systemImage={
                  targetDeviceId === device.deviceId
                    ? "checkmark"
                    : DEVICE_SYMBOLS[playbackDeviceKind(device.deviceName)]
                }
                onPress={() => {
                  void Haptics.selectionAsync();
                  selectTarget(device.deviceId);
                }}
              />
            ))}
          </Section>
          {!remoteDevices.length ? (
            <>
              <Divider />
              <Button
                label="No other devices available"
                systemImage="wifi.slash"
                modifiers={[swiftDisabled()]}
              />
            </>
          ) : null}
          {commandError ? (
            <>
              <Divider />
              <Button
                label="Last command failed"
                systemImage="exclamationmark.triangle"
                modifiers={[swiftDisabled()]}
              />
            </>
          ) : null}
        </Menu>
      </Host>
    );
  }

  return (
    <>
      <AdaptiveGlass interactive style={styles.glass}>
        <Pressable
          onPress={() => {
            void Haptics.selectionAsync();
            setOpen(true);
          }}
          hitSlop={10}
          accessibilityRole="button"
          accessibilityLabel={accessibilityLabel}
          accessibilityState={{ selected: !!targetDevice }}
          style={({ pressed }) => [
            styles.trigger,
            { opacity: pressed ? 0.55 : 1 },
          ]}
        >
          {glyph}
        </Pressable>
      </AdaptiveGlass>

      <Modal
        visible={open}
        transparent
        animationType="fade"
        statusBarTranslucent
        onRequestClose={() => setOpen(false)}
      >
        <Pressable
          accessibilityRole="button"
          accessibilityLabel="Close playback device picker"
          style={styles.backdrop}
          onPress={() => setOpen(false)}
        >
          <Pressable
            accessibilityRole="none"
            onPress={(event) => event.stopPropagation()}
            style={[
              styles.sheet,
              {
                paddingBottom: Math.max(insets.bottom, 16),
                backgroundColor: theme.color.bgElev1,
                borderColor: theme.color.separator,
                boxShadow:
                  theme.scheme === "dark"
                    ? "0 -12px 40px rgba(0,0,0,0.55)"
                    : "0 -12px 40px rgba(0,0,0,0.18)",
              },
            ]}
          >
            <View style={styles.grabberRow}>
              <View
                style={[
                  styles.grabber,
                  { backgroundColor: theme.color.overlayGrabber },
                ]}
              />
            </View>
            <View style={styles.header}>
              <View style={{ flex: 1, gap: 2 }}>
                <Text
                  selectable
                  style={[styles.eyebrow, { color: theme.color.fgMuted }]}
                >
                  Connect
                </Text>
                <Text
                  selectable
                  style={[styles.title, { color: theme.color.fg }]}
                >
                  Playback device
                </Text>
              </View>
              <View style={styles.connectionState}>
                <View
                  style={[
                    styles.connectionDot,
                    {
                      backgroundColor: connected
                        ? theme.color.success
                        : theme.color.fgMuted,
                    },
                  ]}
                />
                <Text
                  selectable
                  style={[styles.connectionText, { color: theme.color.fgMuted }]}
                >
                  {connected ? "Live" : "Reconnecting"}
                </Text>
              </View>
            </View>

            <DeviceRow
              icon={localIcon}
              name="This device"
              detail="Play locally on this phone"
              selected={!targetDeviceId}
              onPress={() => {
                void Haptics.selectionAsync();
                selectTarget(null);
                setOpen(false);
              }}
            />

            <Text
              selectable
              style={[styles.sectionLabel, { color: theme.color.fgMuted }]}
            >
              Available devices
            </Text>
            {remoteDevices.length ? (
              remoteDevices.map((device) => (
                <DeviceRow
                  key={device.deviceId}
                  icon={DEVICE_SYMBOLS[playbackDeviceKind(device.deviceName)]}
                  name={device.deviceName}
                  detail={playbackDeviceStatus(device).label}
                  online
                  selected={targetDeviceId === device.deviceId}
                  onPress={() => {
                    void Haptics.selectionAsync();
                    selectTarget(device.deviceId);
                    setOpen(false);
                  }}
                />
              ))
            ) : (
              <Text
                selectable
                style={[styles.empty, { color: theme.color.fgMuted }]}
              >
                Open Lumen on another device to control it from here.
              </Text>
            )}

            {commandError ? (
              <Text
                selectable
                accessibilityRole="alert"
                style={[
                  styles.error,
                  {
                    color: theme.color.danger,
                    borderColor: theme.color.separator,
                  },
                ]}
              >
                {commandError}
              </Text>
            ) : null}
          </Pressable>
        </Pressable>
      </Modal>
    </>
  );
}

type SymbolName = Parameters<typeof SymbolView>[0]["name"];

/** SF Symbol for each kind of device, matching the web picker's icons. */
const DEVICE_SYMBOLS = {
  tablet: "ipad",
  phone: "iphone",
  web: "globe",
  desktop: "desktopcomputer",
} satisfies Record<PlaybackDeviceKind, SymbolName>;

/** Speaker icon plus the live dot and pending ring, shared by both triggers. */
function TriggerGlyph({
  targetSelected,
  commandPending,
  commandError,
}: {
  targetSelected: boolean;
  commandPending: boolean;
  commandError: boolean;
}) {
  const theme = useTheme();
  return (
    <>
      <SymbolView
        name={targetSelected ? "hifispeaker.2.fill" : "hifispeaker.2"}
        size={Math.round(BUTTON_SIZE * 0.52)}
        tintColor={
          commandError
            ? theme.color.danger
            : targetSelected
              ? theme.color.accent
              : theme.color.fgMuted
        }
      />
      {targetSelected ? (
        <View
          style={[
            styles.liveDot,
            {
              backgroundColor: commandError
                ? theme.color.danger
                : theme.color.success,
              borderColor: theme.color.bgElev1,
            },
          ]}
        />
      ) : null}
      {commandPending ? (
        <View
          style={[styles.pendingRing, { borderColor: theme.color.accent }]}
        />
      ) : null}
    </>
  );
}

function DeviceRow({
  icon,
  name,
  detail,
  online = false,
  selected,
  onPress,
}: {
  icon: SymbolName;
  name: string;
  detail: string;
  online?: boolean;
  selected: boolean;
  onPress: () => void;
}) {
  const theme = useTheme();
  return (
    <Pressable
      onPress={onPress}
      accessibilityRole="button"
      accessibilityLabel={`${name}. ${detail}`}
      accessibilityState={{ selected }}
      style={({ pressed }) => [
        styles.deviceRow,
        {
          opacity: pressed ? 0.62 : 1,
          backgroundColor: selected
            ? theme.scheme === "dark"
              ? "rgba(10,132,255,0.16)"
              : "rgba(0,122,255,0.10)"
            : "transparent",
        },
      ]}
    >
      <View
        style={[
          styles.deviceIcon,
          {
            backgroundColor: theme.color.bgElev2,
            borderColor: selected ? theme.color.accent : theme.color.separator,
          },
        ]}
      >
        <SymbolView
          name={icon}
          size={19}
          tintColor={selected ? theme.color.accent : theme.color.fgMuted}
        />
        {online ? (
          <View
            style={[
              styles.deviceOnline,
              {
                backgroundColor: theme.color.success,
                borderColor: theme.color.bgElev1,
              },
            ]}
          />
        ) : null}
      </View>
      <View style={styles.deviceCopy}>
        <Text
          selectable
          numberOfLines={1}
          style={[styles.deviceName, { color: theme.color.fg }]}
        >
          {name}
        </Text>
        <Text
          selectable
          numberOfLines={1}
          style={[styles.deviceDetail, { color: theme.color.fgMuted }]}
        >
          {detail}
        </Text>
      </View>
      {selected ? (
        <SymbolView name="checkmark" size={16} tintColor={theme.color.accent} />
      ) : null}
    </Pressable>
  );
}

const styles = StyleSheet.create({
  glass: {
    ...BUTTON_FRAME,
    borderRadius: BUTTON_SIZE / 2,
    overflow: "hidden",
  },
  trigger: {
    ...BUTTON_FRAME,
    alignItems: "center",
    justifyContent: "center",
  },
  liveDot: {
    position: "absolute",
    right: 5,
    bottom: 5,
    width: 8,
    height: 8,
    borderRadius: 4,
    borderWidth: 2,
  },
  pendingRing: {
    position: "absolute",
    width: 34,
    height: 34,
    borderRadius: 17,
    borderWidth: 1,
    opacity: 0.5,
  },
  backdrop: {
    flex: 1,
    justifyContent: "flex-end",
    backgroundColor: "rgba(0,0,0,0.48)",
  },
  sheet: {
    borderTopLeftRadius: 28,
    borderTopRightRadius: 28,
    borderCurve: "continuous",
    borderWidth: StyleSheet.hairlineWidth,
    paddingHorizontal: 12,
  },
  grabberRow: {
    height: 22,
    alignItems: "center",
    justifyContent: "center",
  },
  grabber: {
    width: 38,
    height: 5,
    borderRadius: 3,
  },
  header: {
    minHeight: 54,
    paddingHorizontal: 8,
    paddingBottom: 10,
    flexDirection: "row",
    alignItems: "center",
    gap: 12,
  },
  eyebrow: {
    fontSize: 13,
  },
  title: {
    fontSize: 18,
    fontWeight: "600",
  },
  connectionState: {
    flexDirection: "row",
    alignItems: "center",
    gap: 6,
  },
  connectionDot: {
    width: 7,
    height: 7,
    borderRadius: 4,
  },
  connectionText: {
    fontSize: 12,
  },
  sectionLabel: {
    paddingHorizontal: 10,
    paddingTop: 16,
    paddingBottom: 6,
    fontSize: 13,
  },
  deviceRow: {
    minHeight: 62,
    paddingHorizontal: 10,
    paddingVertical: 8,
    borderRadius: 16,
    borderCurve: "continuous",
    flexDirection: "row",
    alignItems: "center",
    gap: 12,
  },
  deviceIcon: {
    position: "relative",
    width: 38,
    height: 38,
    borderRadius: 11,
    borderCurve: "continuous",
    borderWidth: StyleSheet.hairlineWidth,
    alignItems: "center",
    justifyContent: "center",
  },
  deviceOnline: {
    position: "absolute",
    right: -3,
    bottom: -3,
    width: 10,
    height: 10,
    borderRadius: 5,
    borderWidth: 2,
  },
  deviceCopy: {
    flex: 1,
    minWidth: 0,
    gap: 2,
  },
  deviceName: {
    fontSize: 15,
    fontWeight: "600",
  },
  deviceDetail: {
    fontSize: 12,
  },
  empty: {
    paddingHorizontal: 18,
    paddingVertical: 22,
    textAlign: "center",
    fontSize: 13,
    lineHeight: 18,
  },
  error: {
    marginTop: 8,
    paddingHorizontal: 10,
    paddingTop: 10,
    borderTopWidth: StyleSheet.hairlineWidth,
    fontSize: 12,
  },
});
