export type LibraryChange = { kind: "album-cover" | "album"; id: string };
type Listener = (change?: LibraryChange) => void;

class Emitter {
  private listeners = new Set<Listener>();
  on(fn: Listener): () => void {
    this.listeners.add(fn);
    return () => {
      this.listeners.delete(fn);
    };
  }
  emit(change?: LibraryChange): void {
    for (const fn of this.listeners) fn(change);
  }
}

// Fires when the library contents may have changed (uploads, admin rescan).
// Library/Favorites/Recent pages subscribe to refresh themselves.
export const libraryChanged = new Emitter();
