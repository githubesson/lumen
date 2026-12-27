import { ActionSheetIOS, Alert, Platform, TurboModuleRegistry, type TurboModule } from "react-native";

export interface ActionMenuItem {
  label: string;
  onPress: () => void;
  destructive?: boolean;
  disabled?: boolean;
}

// RN's Alert wrapper only exposes three buttons. Its Android dialog also
// supports a scrollable list with zero-based row indices and a Cancel button.
interface AndroidDialog extends TurboModule {
  getConstants(): { buttonClicked: string };
  showAlert(
    config: { title: string; items: string[]; buttonNegative: string; cancelable: boolean },
    onError: (message: string) => void,
    onAction: (action: string, index?: number) => void,
  ): void;
}

/**
 * The iOS action sheet shows disabled choices. Android omits them and
 * switches to a list when the actions and Cancel exceed three buttons.
 */
export function showActionMenu({
  title,
  message,
  items,
  tintColor,
  userInterfaceStyle,
  anchor,
}: {
  title?: string;
  message?: string;
  items: ActionMenuItem[];
  tintColor?: string;
  userInterfaceStyle?: "light" | "dark";
  /** iPad popover source (a native node handle). */
  anchor?: number;
}): void {
  if (Platform.OS !== "ios") {
    const enabled = items.filter((item) => !item.disabled);
    if (Platform.OS === "android" && enabled.length > 2) {
      const dialog = TurboModuleRegistry.getEnforcing<AndroidDialog>("DialogManagerAndroid");
      const { buttonClicked } = dialog.getConstants();
      dialog.showAlert(
        {
          // Android hides list items when the dialog has a message.
          title: [title, message].filter(Boolean).join("\n"),
          items: enabled.map((item) => item.label),
          buttonNegative: "Cancel",
          cancelable: true,
        },
        (error) => console.warn(error),
        (action, index) => {
          if (action === buttonClicked && index !== undefined) enabled[index]?.onPress();
        },
      );
      return;
    }
    Alert.alert(title ?? "", message, [
      ...enabled.map((item) => ({
        text: item.label,
        onPress: item.onPress,
        style: item.destructive ? ("destructive" as const) : undefined,
      })),
      { text: "Cancel", style: "cancel" as const },
    ]);
    return;
  }

  const cancelButtonIndex = items.length;
  ActionSheetIOS.showActionSheetWithOptions(
    {
      title,
      message,
      options: [...items.map((item) => item.label), "Cancel"],
      cancelButtonIndex,
      destructiveButtonIndex: indicesWhere(items, (item) => item.destructive),
      disabledButtonIndices: indicesWhere(items, (item) => item.disabled),
      tintColor,
      userInterfaceStyle,
      anchor,
    },
    (selectedIndex) => {
      if (selectedIndex === cancelButtonIndex) return;
      items[selectedIndex]?.onPress();
    },
  );
}

function indicesWhere(
  items: ActionMenuItem[],
  predicate: (item: ActionMenuItem) => boolean | undefined,
): number[] {
  const indices: number[] = [];
  items.forEach((item, index) => {
    if (predicate(item)) indices.push(index);
  });
  return indices;
}
