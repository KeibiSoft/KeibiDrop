import { Invite, kd } from "./kd";

const DAY = 24 * 60 * 60 * 1000;

/** An open invite link for a friend with a day left, else a new one. A link
 * for a device of your own is never handed out here. */
export async function inviteLink(): Promise<Invite> {
  const { invites } = await kd<{ invites: Invite[] | null }>(["invites"]);
  const soon = Date.now() + DAY;
  const open = (invites ?? [])
    .filter((i) => i.form === "link" && i.trust === "friend" && i.invite_link && Date.parse(i.expires_at) > soon)
    .sort((a, b) => Date.parse(b.expires_at) - Date.parse(a.expires_at))[0];
  return open ?? (await kd<Invite>(["invite", "--link", "--friend"]));
}

/** Whole days until the invite expires, at least one. */
export function daysLeft(invite: Invite): number {
  return Math.max(1, Math.round((Date.parse(invite.expires_at) - Date.now()) / DAY));
}
