import { Component, createRef, type ReactNode } from "react";

interface Props {
  /** The search on screen: a new one gives back any room the last one needed. */
  search: string;
  /** More rows are on their way; they land in the update that clears this. */
  settling: boolean;
  /** The row to hold, or null to let the list lie as it falls. */
  row: () => HTMLElement | null;
  /** Selector of the ancestor the rows scroll in. */
  scroller: string;
  children: ReactNode;
}

type Held = { row: HTMLElement; top: number } | null;

/**
 * Holds a row still on screen while late rows land above it, by scrolling
 * the list under it. Browsers' own scroll anchoring doesn't: it holds the
 * first visible row, and nothing at all in a list that is at its top.
 * A class because only getSnapshotBeforeUpdate sees where the row was.
 */
export default class HoldRow extends Component<Props> {
  private room = createRef<HTMLDivElement>();

  getSnapshotBeforeUpdate(previous: Props): Held {
    if (!previous.settling || this.props.settling) return null;
    const row = this.props.row();
    return row && { row, top: row.getBoundingClientRect().top };
  }

  componentDidUpdate(previous: Props, _state: unknown, held: Held) {
    const room = this.room.current;
    if (room && previous.search !== this.props.search) room.style.height = "";
    const scroller = held?.row.closest<HTMLElement>(this.props.scroller);
    if (!room || !held || !scroller) return;
    const moved = () => held.row.getBoundingClientRect().top - held.top;
    scroller.scrollTop += moved();
    if (moved() < 1) return;
    // The list ends too soon to scroll that far, so lengthen it just enough.
    room.style.height = `${window.innerHeight}px`;
    scroller.scrollTop += moved();
    const spare = scroller.scrollHeight - scroller.clientHeight - scroller.scrollTop;
    room.style.height = `${window.innerHeight - spare}px`;
  }

  render() {
    return (
      <>
        {this.props.children}
        <div ref={this.room} aria-hidden="true" />
      </>
    );
  }
}
