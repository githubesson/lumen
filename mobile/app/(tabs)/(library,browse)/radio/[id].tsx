import { useLocalSearchParams } from "expo-router";
import { useQuery } from "@tanstack/react-query";
import { api, useAuth, errorMessage } from "@music-library/core";
import { EmptyState, retryAction } from "../../../../components/empty-state";
import { MixList } from "../../../../components/library/discovery";
import { useIsOffline } from "../../../../lib/offline-mode";
import { qk } from "../../../../lib/query-keys";

export default function RadioScreen() {
  const { id } = useLocalSearchParams<{ id: string }>();
  const { me } = useAuth();
  const offline = useIsOffline();
  const query = useQuery({
    queryKey: qk.radio(me?.id, id),
    queryFn: ({ signal }) => api.getSongRadio(id, 0, { signal }),
    enabled: !!me && !!id && !offline,
    staleTime: 5 * 60 * 1000,
  });
  return query.data ? <MixList mix={query.data} seed={id} /> : (
    <EmptyState
      fill
      loading={query.isLoading}
      message={offline ? "Go online to start song radio." : errorMessage(query.error, "Song radio is unavailable.")}
      action={offline ? undefined : retryAction(query)}
    />
  );
}
