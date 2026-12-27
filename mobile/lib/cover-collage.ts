/** One cover fills the tile. Repeat two or three covers to fill a 2×2 grid. */
export function coverCollage<T>(covers: readonly T[]): readonly T[] {
  if (covers.length <= 1 || covers.length === 4) return covers;
  return Array.from({ length: 4 }, (_, index) => covers[index % covers.length]);
}
