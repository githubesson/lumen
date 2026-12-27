import { useEffect, useState } from "react";
import { useAuth } from "../context/Auth";
import CenteredCard from "./CenteredCard";
import { Button } from "./Button";

export default function StartupConnection({ onChangeServer }: { onChangeServer?: () => void }) {
  const { status, refreshError, refresh } = useAuth();
  const [slow, setSlow] = useState(false);
  const connecting = status === "loading";

  useEffect(() => {
    if (!connecting) return;
    const timer = setTimeout(() => setSlow(true), 3000);
    return () => clearTimeout(timer);
  }, [connecting]);

  return (
    <CenteredCard title={connecting ? "Connecting to your library" : "Your server is unavailable"}>
      <p role="status" aria-live="polite" className="text-sm text-[var(--muted-foreground)]">
        {connecting
          ? slow ? "This is taking longer than usual. Check your connection or server settings." : "Checking your session…"
          : refreshError}
      </p>
      <div className="flex gap-3 mt-5">
        {!connecting && <Button variant="primary" onClick={() => void refresh()}>Try again</Button>}
        {onChangeServer && <Button onClick={onChangeServer}>Change server</Button>}
      </div>
    </CenteredCard>
  );
}
