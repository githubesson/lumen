import { useEffect, useState } from "react";
import { View } from "react-native";
import { Image, type ImageProps, type ImageSource } from "expo-image";
import { useIsOffline } from "../lib/offline-mode";

type Props = Omit<ImageProps, "source"> & {
  source: ImageSource & { uri: string };
  offlineUri?: string;
};

const LOCAL_URI = /^(file|content|data|ph|asset|assets-library|blob):/i;

/**
 * Expo Image's memory-disk policy can still request missing artwork. In
 * offline mode give the native image loader only local files, including
 * previously cached covers. Don't let a remote placeholder bypass the gate.
 */
export function CachedArtwork({ offlineUri, ...props }: Props) {
  const offline = useIsOffline({ waitForSession: true });
  if (!offline) return <Image {...props} />;
  if (offlineUri && LOCAL_URI.test(offlineUri)) {
    return <Image {...props} source={{ uri: offlineUri }} placeholder={undefined} />;
  }
  const { source, ...rest } = props;
  if (LOCAL_URI.test(source.uri)) return <Image {...props} placeholder={undefined} />;
  const cacheKey = source.cacheKey ?? source.uri;
  return <DiskArtwork key={cacheKey} {...rest} cacheKey={cacheKey} />;
}

function DiskArtwork({ cacheKey, ...props }: Omit<Props, "source"> & { cacheKey: string }) {
  const [uri, setUri] = useState<string>();
  useEffect(() => {
    let current = true;
    void Image.getCachePathAsync(cacheKey)
      .then((path) => {
        if (current && path) setUri(path.startsWith("/") ? "file://" + path : path);
      })
      .catch(() => {
        // A cache miss or eviction is normal. Retry the remote URL on reconnect.
      });
    return () => { current = false; };
  }, [cacheKey]);
  return uri ? (
    <Image {...props} placeholder={undefined} source={{ uri }} />
  ) : (
    <View style={props.style} />
  );
}
