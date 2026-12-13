import {
  type ButtonHTMLAttributes,
  type ReactNode,
  createContext,
  useCallback,
  useContext,
  useEffect,
  useId,
  useRef,
  useState,
} from "react";
import {
  Check,
  CircleAlert,
  CircleCheck,
  Cloud,
  Cloudy,
  Copy,
  Ellipsis,
  HardDrive,
  Info,
  LoaderCircle,
  type LucideIcon,
  Package,
  Server,
  TriangleAlert,
  X,
} from "lucide-react";
import { ApiError } from "./api";
import { formatBytes, percent } from "./format";

// ---- Data hooks -----------------------------------------------------------

/** useLoad runs a loader on mount and on reload(), tracking errors. */
export function useLoad<T>(load: () => Promise<T>, deps: unknown[] = []) {
  const [data, setData] = useState<T | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const run = useCallback(load, deps);
  const reload = useCallback(async () => {
    setLoading(true);
    try {
      setData(await run());
      setError(null);
    } catch (e) {
      setError(message(e));
    } finally {
      setLoading(false);
    }
  }, [run]);
  useEffect(() => {
    reload();
  }, [reload]);
  return { data, error, loading, reload, setData };
}

export function message(e: unknown): string {
  if (e instanceof ApiError || e instanceof Error) return e.message;
  return String(e);
}

/** useAction wraps an async action with busy and error state. */
export function useAction() {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const run = useCallback(async (fn: () => Promise<unknown>): Promise<boolean> => {
    setBusy(true);
    setError(null);
    try {
      await fn();
      return true;
    } catch (e) {
      setError(message(e));
      return false;
    } finally {
      setBusy(false);
    }
  }, []);
  return { busy, error, run, setError };
}

// ---- Toasts -----------------------------------------------------------------

type Tone = "ok" | "bad" | "info";
interface Toast {
  id: number;
  tone: Tone;
  title: string;
  body?: string;
}
const ToastContext = createContext<(tone: Tone, title: string, body?: string) => void>(() => {});

/** useToast returns notify(tone, title, body?). Without a provider it does nothing. */
export const useToast = () => useContext(ToastContext);

export function ToastProvider({ children }: { children: ReactNode }) {
  const [toasts, setToasts] = useState<Toast[]>([]);
  const next = useRef(1);
  const dismiss = useCallback((id: number) => setToasts((t) => t.filter((x) => x.id !== id)), []);
  const notify = useCallback(
    (tone: Tone, title: string, body?: string) => {
      const id = next.current++;
      setToasts((t) => [...t.slice(-3), { id, tone, title, body }]);
      setTimeout(() => dismiss(id), tone === "bad" ? 8000 : 4500);
    },
    [dismiss],
  );
  return (
    <ToastContext.Provider value={notify}>
      {children}
      <div className="toasts" role="status" aria-live="polite">
        {toasts.map((t) => {
          const Lead = t.tone === "ok" ? CircleCheck : t.tone === "bad" ? CircleAlert : Info;
          return (
            <div key={t.id} className={`toast ${t.tone}`}>
              <Lead size={18} className="lead" aria-hidden />
              <div className="grow">
                <div style={{ fontWeight: 600 }}>{t.title}</div>
                {t.body && <div className="muted small">{t.body}</div>}
              </div>
              <button className="btn ghost sm icon" aria-label="Dismiss" onClick={() => dismiss(t.id)}>
                <X size={14} />
              </button>
            </div>
          );
        })}
      </div>
    </ToastContext.Provider>
  );
}

// ---- Buttons ----------------------------------------------------------------

type Variant = "primary" | "secondary" | "ghost" | "danger";

export function Button({
  variant = "secondary",
  size,
  icon: Icon,
  loading,
  children,
  className,
  ...rest
}: ButtonHTMLAttributes<HTMLButtonElement> & { variant?: Variant; size?: "sm"; icon?: LucideIcon; loading?: boolean }) {
  const cls = ["btn", variant !== "secondary" && variant, size, !children && "icon", className].filter(Boolean).join(" ");
  const s = size === "sm" ? 14 : 16;
  return (
    <button className={cls} disabled={loading || rest.disabled} {...rest}>
      {loading ? <LoaderCircle size={s} className="spin" aria-hidden /> : Icon && <Icon size={s} aria-hidden />}
      {children}
    </button>
  );
}

/** LinkButton is an anchor styled as a button. */
export function LinkButton({
  href,
  icon: Icon,
  children,
  variant = "secondary",
  size,
  className,
}: {
  href: string;
  icon?: LucideIcon;
  children: ReactNode;
  variant?: Variant;
  size?: "sm";
  className?: string;
}) {
  return (
    <a href={href} className={["btn", variant !== "secondary" && variant, size, className].filter(Boolean).join(" ")}>
      {Icon && <Icon size={size === "sm" ? 14 : 16} aria-hidden />}
      {children}
    </a>
  );
}

// ---- Status ------------------------------------------------------------------

export type BadgeTone = "neutral" | "accent" | "ok" | "warn" | "bad";

export function Badge({ tone = "neutral", dot, children, title }: { tone?: BadgeTone; dot?: boolean; children: ReactNode; title?: string }) {
  return (
    <span className={`badge ${tone}`} title={title}>
      {dot && <span className={`dot ${tone}`} style={{ boxShadow: "none", width: 6, height: 6 }} />}
      {children}
    </span>
  );
}

const healthText = { healthy: "Healthy", degraded: "Repairing", attention: "Needs attention", lost: "Files lost" } as const;
const healthTone = { healthy: "ok", degraded: "warn", attention: "bad", lost: "bad" } as const;

export function Health({ health }: { health?: string }) {
  const h = (health ?? "attention") as keyof typeof healthText;
  return (
    <Badge tone={healthTone[h] ?? "bad"} dot>
      {healthText[h] ?? healthText.attention}
    </Badge>
  );
}

export function healthToneOf(health?: string): "ok" | "warn" | "bad" {
  return healthTone[(health ?? "attention") as keyof typeof healthTone] ?? "bad";
}

export function Avatar({ name, size }: { name: string; size?: "sm" }) {
  const initials = name
    .split(/[.\-_\s]+/)
    .filter(Boolean)
    .slice(0, 2)
    .map((p) => p[0]!.toUpperCase())
    .join("");
  return (
    <span className={`avatar${size ? " " + size : ""}`} aria-hidden>
      {initials || "?"}
    </span>
  );
}

const providerIcons: Record<string, LucideIcon> = { gdrive: Cloud, onedrive: Cloudy, s3: Package, folder: HardDrive };

/** providerIcon is the icon component for a provider. */
export function providerIcon(provider: string): LucideIcon {
  return providerIcons[provider] ?? Server;
}

export function ProviderIcon({ provider, size = 18 }: { provider: string; size?: number }) {
  const Icon = providerIcons[provider] ?? Server;
  return <Icon size={size} aria-hidden />;
}

// ---- Layout ------------------------------------------------------------------

export function PageHeader({ title, eyebrow, subtitle, actions }: { title: ReactNode; eyebrow?: ReactNode; subtitle?: ReactNode; actions?: ReactNode }) {
  return (
    <header className="page-header">
      <div style={{ minWidth: 0 }}>
        {eyebrow && <div className="eyebrow">{eyebrow}</div>}
        <h1>{title}</h1>
        {subtitle && <p>{subtitle}</p>}
      </div>
      {actions && <div className="actions">{actions}</div>}
    </header>
  );
}

export function Card({ title, subtitle, actions, children, className, footer }: { title?: ReactNode; subtitle?: ReactNode; actions?: ReactNode; children?: ReactNode; className?: string; footer?: ReactNode }) {
  return (
    <section className={`card${className ? " " + className : ""}`}>
      {(title || actions) && (
        <div className="card-head">
          <div style={{ minWidth: 0 }}>
            {title && <h2>{title}</h2>}
            {subtitle && <p>{subtitle}</p>}
          </div>
          {actions && <div className="actions">{actions}</div>}
        </div>
      )}
      {children}
      {footer && <div className="card-foot">{footer}</div>}
    </section>
  );
}

export function Stat({ icon: Icon, tone, label, value, hint }: { icon: LucideIcon; tone?: "ok" | "warn" | "bad" | "neutral"; label: string; value: ReactNode; hint?: ReactNode }) {
  return (
    <div className="card stat">
      <div className={`tile-icon${tone ? " " + tone : ""}`}>
        <Icon size={18} aria-hidden />
      </div>
      <div style={{ minWidth: 0 }}>
        <div className="stat-label">{label}</div>
        <div className="stat-value">{value}</div>
        {hint && <div className="stat-hint">{hint}</div>}
      </div>
    </div>
  );
}

export function Empty({ icon: Icon, title, children, action }: { icon: LucideIcon; title: string; children?: ReactNode; action?: ReactNode }) {
  return (
    <div className="card empty">
      <div className="tile-icon">
        <Icon size={22} aria-hidden />
      </div>
      <h3>{title}</h3>
      {children && <p>{children}</p>}
      {action && <div className="actions">{action}</div>}
    </div>
  );
}

export function Skeleton({ height = 16, width = "100%", style }: { height?: number; width?: number | string; style?: React.CSSProperties }) {
  return <div className="skeleton" style={{ height, width, ...style }} aria-hidden />;
}

/** Loading is a page-shaped placeholder while data arrives. */
export function Loading({ rows = 3 }: { rows?: number }) {
  return (
    <div className="stack" aria-busy="true" aria-label="Loading">
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} className="card" style={{ padding: 18 }}>
          <Skeleton height={14} width="30%" />
          <Skeleton height={10} width="70%" style={{ marginTop: 12 }} />
          <Skeleton height={8} style={{ marginTop: 14 }} />
        </div>
      ))}
    </div>
  );
}

// ---- Alerts ------------------------------------------------------------------

export function Alert({ tone = "info", title, children, action }: { tone?: "info" | "ok" | "warn" | "bad"; title?: ReactNode; children?: ReactNode; action?: ReactNode }) {
  const Icon = tone === "ok" ? CircleCheck : tone === "warn" ? TriangleAlert : tone === "bad" ? CircleAlert : Info;
  return (
    <div className={`alert ${tone}`} role={tone === "bad" ? "alert" : undefined}>
      <Icon size={17} aria-hidden />
      <div className="grow">
        {title && <strong>{title} </strong>}
        {children}
      </div>
      {action && <div className="alert-action">{action}</div>}
    </div>
  );
}

export function ErrorBanner({ error }: { error: string | null | undefined }) {
  if (!error) return null;
  return <Alert tone="bad">{error}</Alert>;
}

export function Notice({ children, kind = "info" }: { children: ReactNode; kind?: "info" | "ok" | "warn" }) {
  return <Alert tone={kind}>{children}</Alert>;
}

// ---- Meters ------------------------------------------------------------------

/** CapacityMeter splits an account into pool data, other use and free space. */
export function CapacityMeter({ total, used, pool = 0, thin }: { total: number; used: number; pool?: number; thin?: boolean }) {
  if (total <= 0) {
    return (
      <div className={`meter${thin ? " thin" : ""}`} title="The provider reports no capacity limit">
        <span className="pool" style={{ width: pool > 0 ? "4%" : 0 }} />
      </div>
    );
  }
  const p = Math.min(100, (pool / total) * 100);
  const o = Math.min(100 - p, (Math.max(0, used - pool) / total) * 100);
  return (
    <div
      className={`meter${thin ? " thin" : ""}`}
      role="meter"
      aria-valuemin={0}
      aria-valuemax={total}
      aria-valuenow={used}
      aria-label={`${formatBytes(used)} of ${formatBytes(total)} used`}
    >
      <span className="pool" style={{ width: `${p}%` }} />
      <span className="other" style={{ width: `${o}%` }} />
    </div>
  );
}

/** UsageMeter is used out of a limit, turning amber then red as it fills. */
export function UsageMeter({ used, total, thin }: { used: number; total: number; thin?: boolean }) {
  const p = percent(used, total);
  const cls = p === null ? "pool" : p >= 95 ? "full" : p >= 85 ? "high" : "pool";
  return (
    <div
      className={`meter${thin ? " thin" : ""}`}
      role="meter"
      aria-valuemin={0}
      aria-valuemax={Math.max(total, 1)}
      aria-valuenow={used}
      aria-label={p === null ? `${formatBytes(used)} used` : `${formatBytes(used)} of ${formatBytes(total)} used`}
    >
      <span className={cls} style={{ width: `${p ?? (used > 0 ? 3 : 0)}%` }} />
    </div>
  );
}

// ---- Overlays ----------------------------------------------------------------

export function Modal({
  title,
  description,
  icon: Icon,
  tone,
  onClose,
  children,
  wide,
}: {
  title: string;
  description?: ReactNode;
  icon?: LucideIcon;
  tone?: "ok" | "warn" | "bad" | "neutral";
  onClose: () => void;
  children: ReactNode;
  wide?: boolean;
}) {
  const id = useId();
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", onKey);
    const prev = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    if (!box.current?.contains(document.activeElement)) box.current?.focus();
    return () => {
      window.removeEventListener("keydown", onKey);
      document.body.style.overflow = prev;
    };
  }, [onClose]);
  return (
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <div ref={box} tabIndex={-1} className={`modal${wide ? " wide" : ""}`} role="dialog" aria-modal="true" aria-labelledby={id}>
        <div className="modal-head">
          {Icon && (
            <div className={`tile-icon${tone ? " " + tone : ""}`}>
              <Icon size={18} aria-hidden />
            </div>
          )}
          <div className="grow">
            <h2 id={id}>{title}</h2>
            {description && <p>{description}</p>}
          </div>
          <Button variant="ghost" size="sm" icon={X} aria-label="Close" onClick={onClose} />
        </div>
        {children}
      </div>
    </div>
  );
}

/** Confirm asks before a destructive action. */
export function Confirm(props: { title: string; children: ReactNode; confirmLabel: string; onConfirm: () => Promise<unknown>; onClose: () => void }) {
  const act = useAction();
  return (
    <Modal title={props.title} icon={TriangleAlert} tone="bad" onClose={props.onClose}>
      <div className="modal-body muted">{props.children}</div>
      <div className="modal-body" style={{ paddingTop: 0 }}>
        <ErrorBanner error={act.error} />
      </div>
      <div className="modal-foot">
        <Button onClick={props.onClose}>Cancel</Button>
        <Button
          variant="danger"
          loading={act.busy}
          onClick={async () => {
            if (await act.run(props.onConfirm)) props.onClose();
          }}
        >
          {props.confirmLabel}
        </Button>
      </div>
    </Modal>
  );
}

export interface MenuItem {
  label: string;
  icon?: LucideIcon;
  onSelect: () => void;
  danger?: boolean;
}

/** Menu is a "…" button opening a list of actions. It floats above the page
 * (fixed position) so tables and cards never clip it. */
export function Menu({ label, items }: { label: string; items: (MenuItem | false | null | undefined)[] }) {
  const [pos, setPos] = useState<React.CSSProperties | null>(null);
  const button = useRef<HTMLButtonElement>(null);
  const menu = useRef<HTMLDivElement>(null);
  const list = items.filter(Boolean) as MenuItem[];
  const close = useCallback(() => setPos(null), []);
  const open = () => {
    const r = button.current!.getBoundingClientRect();
    const below = r.bottom + 4 + 40 * list.length < window.innerHeight;
    setPos({
      position: "fixed",
      right: Math.max(8, window.innerWidth - r.right),
      ...(below ? { top: r.bottom + 4 } : { bottom: window.innerHeight - r.top + 4 }),
    });
  };
  useEffect(() => {
    if (!pos) return;
    menu.current?.querySelector<HTMLButtonElement>("button")?.focus();
    const onDown = (e: MouseEvent) => {
      if (!menu.current?.contains(e.target as Node) && !button.current?.contains(e.target as Node)) close();
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        close();
        button.current?.focus();
      }
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        const btns = Array.from(menu.current?.querySelectorAll<HTMLButtonElement>("button") ?? []);
        const i = btns.indexOf(document.activeElement as HTMLButtonElement);
        btns[(i + (e.key === "ArrowDown" ? 1 : -1) + btns.length) % btns.length]?.focus();
      }
    };
    document.addEventListener("mousedown", onDown);
    document.addEventListener("keydown", onKey);
    window.addEventListener("resize", close);
    window.addEventListener("scroll", close, true);
    return () => {
      document.removeEventListener("mousedown", onDown);
      document.removeEventListener("keydown", onKey);
      window.removeEventListener("resize", close);
      window.removeEventListener("scroll", close, true);
    };
  }, [pos, close]);
  return (
    <>
      <button
        ref={button}
        className="btn ghost sm icon"
        aria-label={label}
        aria-haspopup="menu"
        aria-expanded={!!pos}
        onClick={() => (pos ? close() : open())}
      >
        <Ellipsis size={16} aria-hidden />
      </button>
      {pos && (
        <div ref={menu} className="menu" role="menu" aria-label={label} style={pos}>
          {list.map((it) => (
            <button
              key={it.label}
              role="menuitem"
              className={it.danger ? "danger" : undefined}
              onClick={() => {
                close();
                it.onSelect();
              }}
            >
              {it.icon && <it.icon size={15} aria-hidden />}
              {it.label}
            </button>
          ))}
        </div>
      )}
    </>
  );
}

// ---- Forms --------------------------------------------------------------------

export function TextField(props: {
  label: string;
  value: string;
  onChange: (v: string) => void;
  type?: string;
  placeholder?: string;
  help?: ReactNode;
  required?: boolean;
  autoFocus?: boolean;
  autoComplete?: string;
  mono?: boolean;
  /** rows makes it a box for several lines of text, this many high. */
  rows?: number;
}) {
  const id = useId();
  const common = {
    id,
    className: `input${props.mono ? " mono" : ""}`,
    "aria-describedby": props.help ? `${id}-help` : undefined,
    value: props.value,
    placeholder: props.placeholder,
    required: props.required,
    autoFocus: props.autoFocus,
    autoComplete: props.autoComplete,
  };
  return (
    <div className="field">
      <label htmlFor={id}>
        {props.label}
        {props.required && <em aria-hidden> *</em>}
      </label>
      {props.rows ? (
        <textarea {...common} rows={props.rows} onChange={(e) => props.onChange(e.target.value)} />
      ) : (
        <input {...common} type={props.type ?? "text"} onChange={(e) => props.onChange(e.target.value)} />
      )}
      {props.help && <small id={`${id}-help`}>{props.help}</small>}
    </div>
  );
}

export function SelectField({ label, value, onChange, options, help }: { label: string; value: string; onChange: (v: string) => void; options: { value: string; label: string }[]; help?: ReactNode }) {
  const id = useId();
  return (
    <div className="field">
      <label htmlFor={id}>{label}</label>
      <select id={id} className="input" value={value} onChange={(e) => onChange(e.target.value)}>
        {options.map((o) => (
          <option key={o.value} value={o.value}>
            {o.label}
          </option>
        ))}
      </select>
      {help && <small>{help}</small>}
    </div>
  );
}

export function Checkbox({ label, checked, onChange, help }: { label: ReactNode; checked: boolean; onChange: (v: boolean) => void; help?: ReactNode }) {
  return (
    <label className="check">
      <input type="checkbox" checked={checked} onChange={(e) => onChange(e.target.checked)} />
      <span>
        <span style={{ fontWeight: 550 }}>{label}</span>
        {help && <span className="muted small"> — {help}</span>}
      </span>
    </label>
  );
}

/** CopyField shows a value with a button that copies it; wrap shows all
 * of a long value, for writing it down. */
export function CopyField({ value, label, wrap }: { value: string; label?: string; wrap?: boolean }) {
  const [copied, setCopied] = useState(false);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    } catch {
      /* clipboard unavailable (insecure origin): the value stays selectable */
    }
  };
  return (
    <div className="copy">
      <code title={value} className={wrap ? "wrap" : undefined}>
        {value}
      </code>
      <Button variant="ghost" size="sm" icon={copied ? Check : Copy} aria-label={copied ? "Copied" : `Copy ${label ?? "address"}`} onClick={copy} />
    </div>
  );
}

/** The TritonDrive mark's outline: a cloud with two drive bays. The same
 * drawing as docs/assets/logo.svg and the favicon in index.html. */
const LOGO_PATH =
  "M40 91A16 16 0 1 1 41.99 59.12A22 22 0 1 1 86.01 59.12A16 16 0 1 1 88 91ZM49 69h22M49 80h22M81 69h0M81 80h0";

/** Logo is the TritonDrive mark, drawn like the TritonNET logo: a line
 * cloud in a teal-to-indigo gradient. */
export function Logo({ size = 30 }: { size?: number }) {
  // Each mark has its own gradient: if they shared one, hiding the mark
  // that holds it (the sidebar's, on a phone) would blank the others.
  const id = "logo-" + useId().replace(/[^\w-]/g, "");
  return (
    <span className="brand-mark" style={{ width: size, height: size }} aria-hidden>
      <svg width={size} height={size} viewBox="17 17 94 94" fill="none">
        <defs>
          <linearGradient id={id} gradientUnits="userSpaceOnUse" x1="0" y1="34" x2="0" y2="94">
            <stop offset="0" stopColor="#16e9d8" />
            <stop offset="0.5" stopColor="#3ab3e2" />
            <stop offset="1" stopColor="#5e76ec" />
          </linearGradient>
        </defs>
        <path d={LOGO_PATH} stroke={`url(#${id})`} strokeWidth="6" strokeLinecap="round" strokeLinejoin="round" />
      </svg>
    </span>
  );
}
