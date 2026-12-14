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
  if (a.problem?.kind === "refused") {
    if (secretRefused(a)) return { label: "App secret refused", tone: "bad" };
    return { label: oauthProviders.includes(a.provider) ? "Sign-in refused" : a.provider === "s3" ? "Key refused" : "Credentials refused", tone: "bad" };
  }
  if (!a.healthy) return { label: "Unreachable", tone: "bad" };
  if (a.full) return { label: "Full", tone: "warn" };
  return null;
}

/** The providers whose accounts are signed in to, not given keys. */
export const oauthProviders = ["gdrive", "onedrive"];

/**
 * secretRefused says Microsoft refuses the node's app secret for a OneDrive
 * account: a new secret in Settings mends it, not a new sign-in (ADR-0053).
 */
export function secretRefused(a: Account): boolean {
  return a.provider === "onedrive" && a.problem?.kind === "refused" && !!a.problem.message?.includes("client secret");
}

/** troubleText says what is wrong with a pool member, and what TritonDrive does about it, on its card. */
export function troubleText(a: Account): string | null {
  const p = a.problem;
  const said = p?.message ? `: ${p.message}` : "";
  if (p?.kind === "refused") {
    const when = `first refused ${agoInSentence(p.since)}`;
    if (a.provider === "gdrive")
      return `Google refuses this account's sign-in (${when})${said}. New data goes to the other accounts, if there are enough of them. Sign in again as the same Google account to give TritonDrive access back.`;
    if (secretRefused(a))
      return `Microsoft refuses the app's client secret (${when}): it has expired, or was replaced. New data goes to the other accounts, if there are enough of them. Enter a new secret in Settings, under OneDrive sign-in. The account needs no new sign-in.`;
    if (a.provider === "onedrive")
      return `Microsoft refuses this account's sign-in (${when})${said}. New data goes to the other accounts, if there are enough of them. Sign in again as the same Microsoft account to give TritonDrive access back.`;
    if (a.provider === "s3")
      return `The provider refuses this account's key (${when})${said}. New data goes to the other accounts, if there are enough of them. If the key was replaced or deleted, give TritonDrive the new one; otherwise check that it is active and may use the bucket.`;
    return `The provider refuses this account's credentials (${when})${said}. New data goes to the other accounts, if there are enough of them. Give TritonDrive new ones if they changed.`;
  }
  if (!a.healthy) {
    const when = p ? ` (first failed ${agoInSentence(p.since)})` : "";
    return `Not answering${when}${said}. New data goes to the other accounts, if there are enough of them, and reads use the other copies, until it answers again.`;
  }
  if (a.full) return "Full: the provider refused a write for lack of space. New data goes to the other accounts, if there are enough of them, until it has room again.";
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
  if ((pool.blocked ?? []).length > 0) return "Too few accounts take uploads for some volumes";
  return "An account in the pool is unreachable or full";
}
