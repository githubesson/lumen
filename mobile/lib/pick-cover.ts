import * as ImagePicker from "expo-image-picker";

export async function pickCover(onError: (message: string) => void, crop?: "square") {
  const options: ImagePicker.ImagePickerOptions = crop === "square"
    ? { allowsEditing: true, aspect: [1, 1] }
    : {};
  let result: ImagePicker.ImagePickerResult;
  try {
    result = await ImagePicker.launchImageLibraryAsync({
      mediaTypes: ["images"],
      // Re-encode HEIC photos to JPEG so the server can decode them.
      quality: 0.9,
      ...options,
    });
  } catch {
    onError("Couldn't open the photo library");
    return null;
  }
  if (result.canceled || !result.assets.length) return null;
  const asset = result.assets[0];
  return {
    fileSize: asset.fileSize,
    file: {
      uri: asset.uri,
      name: asset.fileName ?? "cover.jpg",
      type: asset.mimeType ?? "image/jpeg",
    },
  };
}
