import { Clipboard, showHUD } from "@raycast/api";
import { daysLeft, inviteLink } from "./invite";
import { failureToast } from "./problem";

// Copies an invite link for a friend. They open it; the app on this side
// shows their name and the safety words and waits for Connect. Nothing
// connects by itself.
export default async function Command() {
  try {
    const invite = await inviteLink();
    await Clipboard.copy(invite.invite_link);
    const days = daysLeft(invite);
    await showHUD(`Invite link copied. It works for ${days} ${days === 1 ? "day" : "days"}.`);
  } catch (error) {
    await failureToast(error);
  }
}
