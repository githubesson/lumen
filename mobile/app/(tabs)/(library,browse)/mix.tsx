import { useLocalSearchParams } from "expo-router";
import { EmptyState, retryAction } from "../../../components/empty-state";
import { MixList, useDiscovery } from "../../../components/library/discovery";

export default function MixScreen() {
  const { id } = useLocalSearchParams<{ id: string }>();
  const query = useDiscovery();
  const data = query.data;
  const mix = data && [...data.mixes, data.release_radar].find((item) => item.id === id);
  return mix ? <MixList mix={mix} /> : (
    <EmptyState fill loading={query.isLoading} message="This mix is unavailable." action={retryAction(query)} />
  );
}
