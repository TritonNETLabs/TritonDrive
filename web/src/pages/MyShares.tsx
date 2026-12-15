import { useState } from "react";
import { FolderOpen, KeyRound, Plug, Share2, Trash2 } from "lucide-react";
import { api, type Share, type User } from "../api";
import { Alert, Badge, Button, Card, CopyField, Empty, ErrorBanner, LinkButton, Loading, PageHeader, useAction, useLoad } from "../components";
import { myFilesHref } from "./Files";
import { MyLinks } from "./Links";
import { S3Keys } from "./S3Keys";
import { AllShares, Connect, absolute, uncPath, webdavTop } from "./Shares";

/** MyShares is the home page of someone who is not an administrator: the
 * shares they can use, to browse here or connect to, and their share
 * password. */
export function MyShares({ user, sftpPort, smb = false, s3, nfsLocks = false, ssoName }: { user: User; sftpPort: number; smb?: boolean; s3?: string; nfsLocks?: boolean; ssoName?: string }) {
  const shares = useLoad(() => api.myShares());
  const [connecting, setConnecting] = useState<Share | null>(null);
  return (
    <>
      <PageHeader title="My shares" subtitle="Folders shared with you. Browse one here, map it as a network drive, or connect with an SFTP client." />
      <div className="stack">
        {user.sso && <SharePassword user={user} ssoName={ssoName} />}
        {smb && <SMBPassword user={user} />}
        {s3 && <S3Keys endpoint={s3} makesBuckets={!!user.buckets} />}
        <ErrorBanner error={shares.error} />
        {!shares.data && !shares.error && <Loading rows={2} />}
        {shares.data?.length === 0 && (
          <Empty icon={Share2} title="Nothing is shared with you yet">
            Ask an administrator to give you access to a share.
          </Empty>
        )}
        {!!shares.data?.length && <AllShares address={absolute(webdavTop(shares.data[0].webdav))} />}
        {!!shares.data?.length && (
          <div className="grid-auto">
            {shares.data.map((s) => {
              const writable = s.access[0]?.writable ?? false;
              return (
                <article key={s.name} className="card item-card" aria-label={s.name}>
                  <div className="item-head">
                    <div className="tile-icon">
                      <FolderOpen size={18} aria-hidden />
                    </div>
                    <div style={{ flex: 1, minWidth: 0 }}>
                      <div className="item-title truncate">{s.name}</div>
                    </div>
                    <Badge tone={writable ? "accent" : "neutral"}>{writable ? "Read & write" : "Read only"}</Badge>
                  </div>
                  <div>
                    <div className="copy-label">WebDAV</div>
                    <CopyField value={absolute(s.webdav)} label="WebDAV address" />
                  </div>
                  {s.smb && (
                    <div>
                      <div className="copy-label">SMB</div>
                      <CopyField value={uncPath(s.smb)} label="SMB address" />
                    </div>
                  )}
                  <div className="faint small">
                    Sign in as <strong>{user.name}</strong>
                  </div>
                  <div className="row" style={{ gap: 8, flexWrap: "wrap" }}>
                    <LinkButton href={myFilesHref(s.name, "/")} size="sm" variant="primary" icon={FolderOpen}>
                      Browse
                    </LinkButton>
                    <Button size="sm" variant="ghost" icon={Plug} onClick={() => setConnecting(s)}>
                      How to connect
                    </Button>
                  </div>
                </article>
              );
            })}
          </div>
        )}
      </div>
      {shares.data?.some((s) => s.links) && (
        <div style={{ marginTop: 16 }}>
          <MyLinks />
        </div>
      )}
      {connecting && <Connect share={connecting} sftpPort={sftpPort} nfsLocks={nfsLocks} onClose={() => setConnecting(null)} />}
    </>
  );
}

/** SMBPassword makes the password for SMB shares, which Windows and Mac
 * network drives use. SMB cannot check other passwords, so it has one of
 * its own: made here at random, and shown once. */
export function SMBPassword({ user }: { user: User }) {
  const [password, setPassword] = useState<string | null>(null);
  const [has, setHas] = useState(user.smb_password ?? false);
  const act = useAction();
  const make = () =>
    act.run(async () => {
      const r = await api.smbPassword();
      setPassword(r.password);
      setHas(true);
    });
  const remove = () =>
    act.run(async () => {
      await api.clearSMBPassword();
      setPassword(null);
      setHas(false);
    });
  return (
    <Card
      title={
        <span className="row" style={{ gap: 8 }}>
          <KeyRound size={16} aria-hidden />
          SMB password
        </span>
      }
      subtitle={`Windows and Mac network drives (SMB) sign in with a password of their own. Use it with the user name ${user.name}.`}
    >
      <div className="card-body">
        {password ? (
          <>
            <Alert tone="ok" title="Your new SMB password">
              Copy it now: it won't be shown again. Any older SMB password has stopped working, and drives signed in with it are disconnected.
            </Alert>
            <CopyField value={password} label="SMB password" />
          </>
        ) : (
          <p className="muted small" style={{ marginTop: 0 }}>
            {has ? "You have an SMB password. Make a new one if you've lost it; the old one stops working." : "You don't have an SMB password yet."}
          </p>
        )}
        <ErrorBanner error={act.error} />
        <div className="row" style={{ gap: 8 }}>
          {!password && (
            <Button variant={has ? "secondary" : "primary"} icon={KeyRound} loading={act.busy} onClick={make}>
              {has ? "Make a new SMB password" : "Make an SMB password"}
            </Button>
          )}
          {has && (
            <Button variant="ghost" icon={Trash2} onClick={remove}>
              Remove it
            </Button>
          )}
        </div>
      </div>
    </Card>
  );
}

/** SharePassword makes the password someone linked to the identity
 * provider uses for shares, which cannot sign in there. It is shown once. */
export function SharePassword({ user, ssoName }: { user: User; ssoName?: string }) {
  const [password, setPassword] = useState<string | null>(null);
  const [has, setHas] = useState(user.share_password);
  const act = useAction();
  const make = () =>
    act.run(async () => {
      const r = await api.sharePassword();
      setPassword(r.password);
      setHas(true);
    });
  return (
    <Card
      title={
        <span className="row" style={{ gap: 8 }}>
          <KeyRound size={16} aria-hidden />
          Share password
        </span>
      }
      subtitle={`Network drives and SFTP clients can't sign in with ${ssoName ?? "single sign-on"}, so shares use their own password. Use it with the user name ${user.name}.`}
    >
      <div className="card-body">
        {password ? (
          <>
            <Alert tone="ok" title="Your new share password">
              Copy it now: it won't be shown again. Any older share password has stopped working.
            </Alert>
            <CopyField value={password} label="share password" />
          </>
        ) : (
          <p className="muted small" style={{ marginTop: 0 }}>
            {has ? "You have a share password. Make a new one if you've lost it; the old one stops working." : "You don't have a share password yet."}
          </p>
        )}
        <ErrorBanner error={act.error} />
        {!password && (
          <Button variant={has ? "secondary" : "primary"} icon={KeyRound} loading={act.busy} onClick={make}>
            {has ? "Make a new share password" : "Make a share password"}
          </Button>
        )}
      </div>
    </Card>
  );
}
