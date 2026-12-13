import { useEffect, useState } from "react";
import {
  Action,
  ActionPanel,
  Color,
  Form,
  Icon,
  Toast,
  getSelectedFinderItems,
  showHUD,
  showToast,
} from "@raycast/api";
import { usePromise } from "@raycast/utils";
import { Contact, kd } from "./kd";
import { Problem, describe } from "./problem";

interface Loaded {
  paths: string[];
  contacts: Contact[];
}

async function load(): Promise<Loaded> {
  let paths: string[] = [];
  try {
    paths = (await getSelectedFinderItems()).map((item) => item.path);
  } catch {
    // Finder was not in front, or nothing was selected: the picker starts
    // empty.
  }
  const contacts = (await kd<Contact[] | null>(["contacts"])) ?? [];
  const usable = contacts.filter((c) => !c.blocked);
  usable.sort((a, b) => Number(b.online) - Number(a.online) || a.name.localeCompare(b.name));
  return { paths, contacts: usable };
}

interface Values {
  paths: string[];
  contact: string;
  note: string;
}

// The files go to one contact as one offer; nothing moves before the friend
// accepts. With no session, kd knocks and connects first, which takes a while.
export default function Command() {
  const { data, isLoading, error, revalidate } = usePromise(load);
  const [paths, setPaths] = useState<string[]>([]);
  const [seeded, setSeeded] = useState(false);
  useEffect(() => {
    if (data && !seeded) {
      setPaths(data.paths);
      setSeeded(true);
    }
  }, [data, seeded]);

  if (error) {
    return <Problem error={error} retry={revalidate} />;
  }
  const contacts = data?.contacts ?? [];

  async function submit(values: Values) {
    if (values.paths.length === 0) {
      await showToast({ style: Toast.Style.Failure, title: "Pick at least one file or folder" });
      return;
    }
    const to = contacts.find((c) => c.fingerprint === values.contact);
    if (!to) {
      await showToast({ style: Toast.Style.Failure, title: "Pick a contact" });
      return;
    }
    const count = values.paths.length;
    const what = count === 1 ? "1 item" : `${count} items`;
    const toast = await showToast({ style: Toast.Style.Animated, title: `Offering ${what} to ${to.name}` });
    const args = ["send", to.fingerprint, ...values.paths];
    const note = values.note.trim();
    if (note) {
      args.push("--note", note);
    }
    try {
      await kd<{ status: string; files: number }>(args, 120_000);
      await showHUD(`Offered ${what} to ${to.name}. They press Accept on their side.`);
    } catch (e) {
      const { title, message } = describe(e);
      toast.style = Toast.Style.Failure;
      toast.title = title;
      toast.message = message;
    }
  }

  return (
    <Form
      isLoading={isLoading}
      actions={
        <ActionPanel>
          <Action.SubmitForm title="Send" icon={Icon.ArrowUp} onSubmit={submit} />
          <Action title="Reload" icon={Icon.ArrowClockwise} onAction={revalidate} />
        </ActionPanel>
      }
    >
      <Form.FilePicker
        id="paths"
        title="Files"
        value={paths}
        onChange={setPaths}
        allowMultipleSelection
        canChooseDirectories
        canChooseFiles
        info="The files selected in Finder are filled in. A folder goes as a whole."
      />
      <Form.Dropdown id="contact" title="To" storeValue>
        {contacts.map((c) => (
          <Form.Dropdown.Item
            key={c.fingerprint}
            value={c.fingerprint}
            title={c.name}
            keywords={c.their_name ? [c.their_name] : undefined}
            icon={{ source: Icon.CircleFilled, tintColor: c.online ? Color.Green : Color.SecondaryText }}
          />
        ))}
      </Form.Dropdown>
      {contacts.length === 0 && !isLoading ? (
        <Form.Description text="No contacts yet. Connect to a friend once and save them as a contact in KeibiDrop." />
      ) : null}
      <Form.TextField id="note" title="Note" placeholder="A few words your friend sees with the offer (optional)" />
      <Form.Description text="Your friend gets the offer with Accept and Decline. Nothing moves before Accept." />
    </Form>
  );
}
