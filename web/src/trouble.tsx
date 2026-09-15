import type { Account, PoolStatus } from "./api";
import { Badge, type BadgeTone } from "./components";
import { agoInSentence } from "./format";

/** Trouble is what is wrong with a pool member, in a word or two. */
export interface Trouble {
  label: string;
  tone: BadgeTone;
}

/**
 * troubleOf says what is wrong with a pool member (ADR-0041): its provider
 * refuses its credentials, it does not answer, or it is full. Null when
 * nothing is.
 */
export function troubleOf(a: Account): Trouble | null {
  if (a.problem?.kind === "refused") return { label: a.provider === "gdrive" ? "Sign-in refused" : a.provider === "s3" ? "Key refused" : "Credentials refused", tone: "bad" };
  if (!a.healthy) return { label: "Unreachable", tone: "bad" };
  if (a.full) return { label: "Full", tone: "warn" };
  return null;
}

/** troubleText says what is wrong with a pool member, and what TritonDrive does about it, on its card. */
export function troubleText(a: Account): string | null {
  const p = a.problem;
  const said = p?.message ? `: ${p.message}` : "";
  if (p?.kind === "refused") {
    const when = `first refused ${agoInSentence(p.since)}`;
    if (a.provider === "gdrive")
      return `Google refuses this account's sign-in (${when})${said}. New data goes to the other accounts. Sign in again as the same Google account to give TritonDrive access back.`;
    if (a.provider === "s3")
      return `The provider refuses this account's key (${when})${said}. New data goes to the other accounts. If the key was replaced or deleted, give TritonDrive the new one; otherwise check that it is active and may use the bucket.`;
    return `The provider refuses this account's credentials (${when})${said}. New data goes to the other accounts. Give TritonDrive new ones if they changed.`;
  }
  if (!a.healthy) {
    const when = p ? ` (first failed ${agoInSentence(p.since)})` : "";
    return `Not answering${when}${said}. New data goes to the other accounts, and reads use the other copies, until it answers again.`;
  }
  if (a.full) return "Full: the provider refused a write for lack of space. New data goes to the other accounts until it has room again.";
  return null;
}

/** TroubleBadge is a pool member's trouble as a badge, or nothing. */
export function TroubleBadge({ account }: { account: Account }) {
  const t = troubleOf(account);
  if (!t) return null;
  return (
    <Badge tone={t.tone} dot title={troubleText(account) ?? undefined}>
      {t.label}
    </Badge>
  );
}

function plural(n: number, one: string, many = one + "s") {
  return `${n.toLocaleString()} ${n === 1 ? one : many}`;
}

/** healthTitle says in a line what the pool's health is about. */
export function healthTitle(pool: PoolStatus): string {
  switch (pool.health) {
    case "healthy":
      return "Every block has its full redundancy";
    case "degraded":
      return `${plural(pool.degraded_blocks ?? 0, "block is", "blocks are")} missing a copy; ${(pool.repair_queue ?? 0).toLocaleString()} queued for repair`;
    case "lost": {
      const n = pool.lost_blocks ?? 0;
      return `${plural(n, "block")} lost: the files using ${n === 1 ? "it" : "them"} can't be read`;
    }
  }
  const troubled = (pool.accounts ?? []).flatMap((a) => {
    const t = troubleOf(a);
    return t ? [`${a.name} (${t.label.toLowerCase()})`] : [];
  });
  if (troubled.length === 1) return `An account needs attention: ${troubled[0]}`;
  if (troubled.length > 1) return `${troubled.length} accounts need attention: ${troubled.join(", ")}`;
  return "An account in the pool is unreachable or full";
}
