import {
  Action,
  ActionPanel,
  Alert,
  Clipboard,
  Color,
  Icon,
  Keyboard,
  List,
  Toast,
  confirmAlert,
  showHUD,
  showToast,
} from "@raycast/api";
import { useCachedPromise } from "@raycast/utils";
import { bytes, describePath, perSecond } from "./format";
import { daysLeft, inviteLink } from "./invite";
import { PeerInfo, Status, kd } from "./kd";
import { Problem, describe } from "./problem";

interface Loaded {
  status: Status;
  peer?: PeerInfo;
}

async function load(): Promise<Loaded> {
  const status = await kd<Status>(["status"]);
  let peer: PeerInfo | undefined;
  if (status.running) {
    try {
      peer = await kd<PeerInfo>(["peer-info"]);
    } catch {
      // The session may have ended between the two calls.
    }
  }
  return { status, peer };
}

async function copyInviteLink() {
  try {
    const invite = await inviteLink();
    await Clipboard.copy(invite.invite_link);
    const days = daysLeft(invite);
    await showHUD(`Invite link copied. It works for ${days} ${days === 1 ? "day" : "days"}.`);
  } catch (e) {
    const { title, message } = describe(e);
    await showToast({ style: Toast.Style.Failure, title, message });
  }
}

async function disconnect(revalidate: () => void) {
  const sure = await confirmAlert({
    title: "Disconnect from your friend?",
    message: "The Teleport folder closes. Files already received stay where they are.",
    primaryAction: { title: "Disconnect", style: Alert.ActionStyle.Destructive },
  });
  if (!sure) {
    return;
  }
  try {
    await kd(["disconnect"], 60_000);
    await showToast({ style: Toast.Style.Success, title: "Disconnected" });
  } catch (e) {
    const { title, message } = describe(e);
    await showToast({ style: Toast.Style.Failure, title, message });
  }
  revalidate();
}

// What kd status and kd peer-info say, as a list: the session, the friend,
// the path, what is moving, the files and the Teleport folder.
export default function Command() {
  const { data, isLoading, error, revalidate } = useCachedPromise(load, [], { keepPreviousData: true });
  if (error && !data) {
    return <Problem error={error} retry={revalidate} />;
  }
  const s = data?.status;
  const peer = data?.peer;
  const connected = Boolean(s?.running);

  const common = (
    <>
      <Action
        title="Refresh"
        icon={Icon.ArrowClockwise}
        shortcut={Keyboard.Shortcut.Common.Refresh}
        onAction={revalidate}
      />
      {connected ? (
        <Action
          title="Disconnect"
          icon={Icon.XMarkCircle}
          style={Action.Style.Destructive}
          onAction={() => disconnect(revalidate)}
        />
      ) : (
        <Action title="Copy My Invite Link" icon={Icon.Link} onAction={copyInviteLink} />
      )}
      {s?.fingerprint ? <Action.CopyToClipboard title="Copy My Code" content={s.fingerprint} /> : null}
    </>
  );
  const actions = <ActionPanel>{common}</ActionPanel>;

  return (
    <List isLoading={isLoading} navigationTitle="KeibiDrop">
      <List.Section title="Session">
        <List.Item
          icon={{ source: Icon.CircleFilled, tintColor: connected ? Color.Green : Color.SecondaryText }}
          title={s?.state_text || (connected ? "Connected" : "Not connected")}
          accessories={connected ? [{ text: describePath(s?.connection_mode, s?.rtc_lane) }] : []}
          actions={actions}
        />
        {connected ? (
          <List.Item
            icon={Icon.Person}
            title={peer?.peer_name || "A device without a name"}
            subtitle={peer?.safety_words ? `Safety words: ${peer.safety_words}` : undefined}
            accessories={peer?.peer_kind ? [{ text: peer.peer_kind }] : []}
            actions={actions}
          />
        ) : null}
      </List.Section>
      {connected && s?.throughput ? (
        <List.Section title="Moving now">
          <List.Item
            icon={Icon.ArrowDown}
            title="Receiving"
            accessories={[{ text: perSecond(s.throughput.recv_bps) }]}
            actions={actions}
          />
          <List.Item
            icon={Icon.ArrowUp}
            title="Sending"
            accessories={[{ text: perSecond(s.throughput.sent_bps) }]}
            actions={actions}
          />
        </List.Section>
      ) : null}
      {s ? (
        <List.Section title="Files">
          <List.Item
            icon={Icon.Document}
            title="Shared by you"
            accessories={[{ text: String(s.local_files) }]}
            actions={actions}
          />
          <List.Item
            icon={Icon.Document}
            title="Shared with you"
            accessories={[{ text: String(s.remote_files) }]}
            actions={actions}
          />
        </List.Section>
      ) : null}
      {s ? (
        <List.Section title="Teleport">
          {s.fuse && s.mount_path ? (
            <List.Item
              icon={Icon.Folder}
              title={s.mount_path}
              accessories={[{ text: s.mount_ready ? "Open" : "Not mounted" }]}
              actions={
                <ActionPanel>
                  {s.mount_ready ? <Action.ShowInFinder title="Open the Teleport Folder" path={s.mount_path} /> : null}
                  {common}
                </ActionPanel>
              }
            />
          ) : (
            <List.Item icon={Icon.Folder} title="Off" subtitle="Files arrive in the inbox" actions={actions} />
          )}
        </List.Section>
      ) : null}
      {s?.credit?.level && s.credit.level !== "ok" ? (
        <List.Section title="Relay credit">
          <List.Item
            icon={Icon.Coins}
            title={s.credit.notice || s.credit.level}
            accessories={s.credit.wallet_gb !== undefined ? [{ text: bytes(s.credit.wallet_gb * 1e9) }] : []}
            actions={
              <ActionPanel>
                {s.credit.buy_url ? <Action.OpenInBrowser title="Add Credit" url={s.credit.buy_url} /> : null}
                {common}
              </ActionPanel>
            }
          />
        </List.Section>
      ) : null}
    </List>
  );
}
