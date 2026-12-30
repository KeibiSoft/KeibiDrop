import {
  Action,
  ActionPanel,
  Clipboard,
  Icon,
  List,
  Toast,
  open,
  openExtensionPreferences,
  showToast,
} from "@raycast/api";
import { INSTALL_PAGE, KdError, START_COMMAND } from "./kd";

interface Words {
  title: string;
  message: string;
}

/** What to tell the person for a failure, and what they can do next. */
export function describe(error: unknown): Words {
  const e = error instanceof KdError ? error : undefined;
  if (e?.kind === "missing") {
    return {
      title: "KeibiDrop is not installed",
      message:
        "The kd command was not found. Install KeibiDrop, or name the path to kd in the extension's preferences.",
    };
  }
  if (e?.kind === "not_running") {
    return {
      title: "The kd daemon is not running",
      message: `Start it in a terminal with: ${START_COMMAND}`,
    };
  }
  return {
    title: "KeibiDrop could not do that",
    message: error instanceof Error ? error.message : String(error),
  };
}

/** The empty view a command shows instead of its content when kd failed. */
export function Problem({ error, retry }: { error: unknown; retry?: () => void }) {
  const e = error instanceof KdError ? error : undefined;
  const { title, message } = describe(error);
  const again = retry ? <Action title="Try Again" icon={Icon.ArrowClockwise} onAction={retry} /> : null;
  if (e?.kind === "missing") {
    return (
      <List>
        <List.EmptyView
          icon={Icon.Download}
          title={title}
          description={message}
          actions={
            <ActionPanel>
              <Action.OpenInBrowser title="Open the Install Page" url={INSTALL_PAGE} />
              <Action title="Open Extension Preferences" icon={Icon.Gear} onAction={openExtensionPreferences} />
              {again}
            </ActionPanel>
          }
        />
      </List>
    );
  }
  if (e?.kind === "not_running") {
    return (
      <List>
        <List.EmptyView
          icon={Icon.Power}
          title={title}
          description={message}
          actions={
            <ActionPanel>
              <Action.CopyToClipboard title="Copy the Start Command" content={START_COMMAND} />
              {again}
            </ActionPanel>
          }
        />
      </List>
    );
  }
  return (
    <List>
      <List.EmptyView
        icon={Icon.ExclamationMark}
        title={title}
        description={message}
        actions={<ActionPanel>{again}</ActionPanel>}
      />
    </List>
  );
}

/** The failure toast of a command without a view. */
export async function failureToast(error: unknown): Promise<void> {
  const e = error instanceof KdError ? error : undefined;
  const { title, message } = describe(error);
  const options: Toast.Options = { style: Toast.Style.Failure, title, message };
  if (e?.kind === "missing") {
    options.primaryAction = {
      title: "Open the Install Page",
      onAction: (toast) => {
        void open(INSTALL_PAGE);
        void toast.hide();
      },
    };
  } else if (e?.kind === "not_running") {
    options.primaryAction = {
      title: "Copy the Start Command",
      onAction: (toast) => {
        void Clipboard.copy(START_COMMAND);
        void toast.hide();
      },
    };
  }
  await showToast(options);
}
