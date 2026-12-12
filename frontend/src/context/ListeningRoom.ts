import { createContext } from "react";
import type { ListeningRoom } from "@music-library/core/player/listening-room";

export const ListeningRoomContext = createContext<ListeningRoom | null>(null);
