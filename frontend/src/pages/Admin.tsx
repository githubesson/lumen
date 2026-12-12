import { Download, FolderOpen, Music, Ticket, Users } from "lucide-react";
import { Link, useSearchParams } from "react-router-dom";
import { LibraryAdminSection } from "./AdminLibrary";
import { InvitesAdminSection } from "./AdminInvites";
import { UsersAdminSection } from "./AdminUsers";
import { useTidalAccounts } from "./admin/TidalSection";
import { useAdminRescan } from "./admin/useAdminRescan";

const SECTIONS = [
  { id: "library", label: "Folders", icon: FolderOpen },
  { id: "tidal", label: "TIDAL", icon: Music },
  { id: "imports", label: "Imports", icon: Download },
  { id: "users", label: "Users", icon: Users },
  { id: "invites", label: "Invites", icon: Ticket },
] as const;

export default function Admin() {
  const [params] = useSearchParams();
  const section = SECTIONS.find((s) => s.id === params.get("section"))?.id ?? "library";

  // Keep the two long-running jobs alive while tab-local forms unmount.
  const scan = useAdminRescan(section === "library");
  const tidal = useTidalAccounts(section === "tidal");

  return (
    <div className="view admin-view">
      <h1>Admin</h1>
      <nav className="admin-nav" aria-label="Admin section">
        {SECTIONS.map(({ id, label, icon: Icon }) => (
          <Link
            key={id}
            to={id === "library" ? "/admin" : `/admin?section=${id}`}
            aria-current={section === id ? "page" : undefined}
          >
            <Icon className="size-4" aria-hidden="true" />
            {label}
          </Link>
        ))}
      </nav>
      {section === "users" ? (
        <UsersAdminSection />
      ) : section === "invites" ? (
        <InvitesAdminSection />
      ) : (
        <LibraryAdminSection key={section} section={section} scan={scan} tidal={tidal} />
      )}
    </div>
  );
}
