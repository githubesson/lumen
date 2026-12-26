/** The mini player's track button; a playback error stands in for the artist. */
export function trackButtonLabel(title: string, artist: string, error: string | null): string {
  if (error) {
    // Our own message is a full sentence, a reason from the server often isn't.
    const sentence = /[.!?]$/.test(error) ? error : `${error}.`;
    return `${title}. ${sentence} Tap to open full player.`;
  }
  return artist
    ? `${title} by ${artist}. Tap to open full player.`
    : `${title}. Tap to open full player.`;
}
