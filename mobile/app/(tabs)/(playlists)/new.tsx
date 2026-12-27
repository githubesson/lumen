import { useState } from "react";
import { useRouter } from "expo-router";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import {
  api,
  errorMessage,
  isValidPlaylistName,
  playlistDetailsPayload,
  useAuth,
  type Visibility,
} from "@music-library/core";
import { FormError } from "../../../components/form-field";
import { FormScreen } from "../../../components/form-screen";
import { FormHeader } from "../../../components/header-buttons";
import { PlaylistFields } from "../../../components/playlist-fields";
import { qk } from "../../../lib/query-keys";

/**
 * Create a new playlist from the playlists list.
 * On success, replaces to the new playlist's detail so Back lands back on
 * the list rather than re-presenting this form.
 */
export default function NewPlaylistScreen() {
  const router = useRouter();
  const queryClient = useQueryClient();
  const { me } = useAuth();
  const userId = me?.id;

  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [visibility, setVisibility] = useState<Visibility>("private");

  const createMutation = useMutation({
    mutationFn: () =>
      api.createPlaylist(playlistDetailsPayload({ name, description, visibility })),
    onSuccess: (playlist) => {
      // Must match the user-scoped key the playlists list reads under, or the
      // new playlist never appears until a manual refresh.
      void queryClient.invalidateQueries({ queryKey: qk.playlists(userId) });
      router.replace({
        pathname: "/(tabs)/(playlists)/[id]",
        params: { id: playlist.id },
      });
    },
  });

  const canSubmit = isValidPlaylistName(name) && !createMutation.isPending;

  return (
    <>
      <FormHeader
        submitLabel="Create"
        canSubmit={canSubmit}
        onSubmit={() => createMutation.mutate()}
      />
      <FormScreen>
        <PlaylistFields
          name={name}
          description={description}
          visibility={visibility}
          setName={setName}
          setDescription={setDescription}
          setVisibility={setVisibility}
        />

        <FormError
          message={
            createMutation.isError
              ? errorMessage(createMutation.error, "Couldn't create playlist.")
              : null
          }
        />
      </FormScreen>
    </>
  );
}
