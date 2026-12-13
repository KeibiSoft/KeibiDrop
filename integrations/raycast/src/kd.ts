// The kd command of KeibiDrop, run without a shell. Every verb prints one JSON
// line, {"ok":true,"data":...} or {"ok":false,"error":"...","code":"..."}, and
// the views branch on `code`.
import { execFile } from "node:child_process";
import { accessSync, constants } from "node:fs";
import { homedir } from "node:os";
import { getPreferenceValues } from "@raycast/api";

export const INSTALL_PAGE = "https://keibidrop.com/install.html";
export const START_COMMAND = "kd start";

type Envelope<T> = { ok: true; data: T } | { ok: false; error: string; code: string };

/** Why a call failed, in a form the views can branch on. */
export type KdFailure = "missing" | "not_running" | "kd";

export class KdError extends Error {
  readonly kind: KdFailure;
  readonly code: string;

  constructor(kind: KdFailure, code: string, message: string) {
    super(message);
    this.name = "KdError";
    this.kind = kind;
    this.code = code;
  }
}

interface Preferences {
  kdPath?: string;
  kdSocket?: string;
}

// Where an install puts kd: Homebrew on Apple silicon and on Intel, the
// install script, and the app bundle from the DMG.
const CANDIDATES = [
  "/opt/homebrew/bin/kd",
  "/usr/local/bin/kd",
  "/Applications/KeibiDrop.app/Contents/MacOS/kd",
  `${homedir()}/Applications/KeibiDrop.app/Contents/MacOS/kd`,
];

function runnable(path: string): boolean {
  try {
    accessSync(path, constants.X_OK);
    return true;
  } catch {
    return false;
  }
}

/** The kd command: the preference when set, else the usual places. */
export function findKd(): string | undefined {
  const { kdPath } = getPreferenceValues<Preferences>();
  const pref = kdPath?.trim();
  if (pref) {
    return runnable(pref) ? pref : undefined;
  }
  return CANDIDATES.find(runnable);
}

function firstJsonLine<T>(text: string): Envelope<T> | undefined {
  for (const line of text.split("\n")) {
    const t = line.trim();
    if (!t.startsWith("{")) {
      continue;
    }
    try {
      return JSON.parse(t) as Envelope<T>;
    } catch {
      // Not this line.
    }
  }
  return undefined;
}

/** Runs one kd verb and returns its data, or throws a KdError. */
export function kd<T>(args: string[], timeoutMs = 20_000): Promise<T> {
  const bin = findKd();
  if (!bin) {
    return Promise.reject(new KdError("missing", "missing", "The kd command was not found."));
  }
  const { kdSocket } = getPreferenceValues<Preferences>();
  const env = { ...process.env };
  if (kdSocket?.trim()) {
    env.KD_SOCKET = kdSocket.trim();
  }
  return new Promise((resolve, reject) => {
    execFile(bin, args, { env, timeout: timeoutMs, maxBuffer: 8 * 1024 * 1024 }, (err, stdout, stderr) => {
      // A daemon answer is on stdout; "daemon not running" goes to stderr.
      const answer = firstJsonLine<T>(String(stdout)) ?? firstJsonLine<T>(String(stderr));
      if (answer?.ok) {
        resolve(answer.data);
        return;
      }
      if (answer) {
        const notRunning = answer.code === "not_connected" && answer.error.startsWith("daemon not running");
        reject(new KdError(notRunning ? "not_running" : "kd", answer.code, answer.error));
        return;
      }
      const why = err?.killed
        ? "kd did not answer in time."
        : err
          ? `kd did not answer: ${err.message}`
          : "kd gave no answer.";
      reject(new KdError("kd", "internal", why));
    });
  });
}

/** A row of `kd contacts`. */
export interface Contact {
  name: string;
  fingerprint: string;
  online: boolean;
  last_seen?: string;
  trust?: string;
  kind?: string;
  their_name?: string;
  always_accept?: boolean;
  blocked?: boolean;
  safety_words?: string;
}

/** `kd invite --link` and the rows of `kd invites`. */
export interface Invite {
  id: string;
  form: string;
  secret: string;
  code?: string;
  invite_link: string;
  web_link: string;
  app_link: string;
  qr: string;
  trust: string;
  expires_at: string;
}

/** The part of `kd status` the views show. */
export interface Status {
  running: boolean;
  state?: string;
  state_text?: string;
  connection_status: string;
  connection_mode: string;
  rtc_lane?: boolean;
  fingerprint: string;
  peer_fingerprint?: string;
  fuse: boolean;
  mount_path?: string;
  mount_ready?: boolean;
  throttled?: boolean;
  local_files: number;
  remote_files: number;
  throughput?: { recv_bps: number; sent_bps: number };
  credit?: { wallet_gb?: number; level?: string; notice?: string; buy_url?: string };
}

/** The part of `kd peer-info` the views show. */
export interface PeerInfo {
  peer_fingerprint: string;
  connection_mode: string;
  rtc_lane?: boolean;
  peer_name?: string;
  peer_kind?: string;
  safety_words?: string;
  peer_version?: number;
}
