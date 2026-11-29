const UNITS = ["B", "KB", "MB", "GB", "TB"];

/** 1536 -> "1.5 KB". */
export function bytes(n: number): string {
  let v = Math.max(0, n);
  let i = 0;
  while (v >= 1000 && i < UNITS.length - 1) {
    v /= 1000;
    i += 1;
  }
  return `${i === 0 ? v.toFixed(0) : v.toFixed(1)} ${UNITS[i]}`;
}

export function perSecond(n: number): string {
  return `${bytes(n)}/s`;
}

/** The connection mode of kd status, in words. */
export function describePath(mode: string | undefined, rtcLane: boolean | undefined): string {
  switch (mode) {
    case "lan":
      return "Local network";
    case "bridge":
      return "Through the bridge";
    case "direct":
      return rtcLane ? "Direct, WebRTC" : "Direct";
    default:
      return mode || "Unknown";
  }
}
