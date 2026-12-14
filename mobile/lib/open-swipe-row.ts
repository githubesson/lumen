/** Only one row can rest open. A scroll closes it once, without polling layout. */
let openRow: (() => void) | null = null;

export function closeOpenSwipeRow(except?: () => void) {
  if (!openRow || openRow === except) return;
  const close = openRow;
  openRow = null;
  close();
}

export function registerOpenSwipeRow(close: () => void) {
  closeOpenSwipeRow(close);
  openRow = close;
  return () => {
    if (openRow === close) openRow = null;
  };
}
