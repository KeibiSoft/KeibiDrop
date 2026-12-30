# KeibiDrop for Raycast

Three commands over `kd`, the command-line tool that comes with KeibiDrop.

| Command | Does |
|---|---|
| Send File to Contact | The files selected in Finder go to a contact you pick. Your friend presses Accept before anything moves. |
| Copy My Invite Link | Copies a link a friend opens to connect with you. The link works for seven days. |
| Session Status | Who you are connected to, over which path, what is moving, and the Teleport folder. |

## Needs

- KeibiDrop, from https://keibidrop.com/install.html. The commands look for `kd` in the Homebrew folder, in `/usr/local/bin` and inside the app bundle. The preference "kd command" names another place.
- The `kd` daemon: start it in a terminal with `kd start`. Each command says so when it is not running.

## Preferences

| Preference | Default | Use |
|---|---|---|
| kd command | the usual places | The path to `kd` when it is somewhere else. |
| kd socket | empty: kd's own default | The daemon's socket when `kd start` ran with `KD_SOCKET`. |

## Privacy

The commands talk to the local `kd` daemon only. Nothing leaves the computer except through KeibiDrop itself, end to end encrypted, as always.

## Licence

MIT, see `LICENSE`. KeibiDrop is a separate program under its own licence.

## Developing and publishing

For the maintainer. Raycast publishes from a pull request to
[raycast/extensions](https://github.com/raycast/extensions); the Raycast team
reviews it, and one review round is budgeted for the first submission.

1. `npm install`, then `npm run build` and `npm run lint`. Lint stops on one
   thing until step 2 is done: `author` in `package.json` must be a Raycast
   username. The store API answers 404 for any other value.
2. Set `author` to your Raycast handle (the name in your Raycast account,
   with no `@`).
3. `npm run dev` (that is `ray develop`) with Raycast installed and signed in:
   the three commands appear in Raycast while it runs. Try each one against a
   running `kd` daemon, then with the daemon stopped and with `kd` moved away,
   to see the two empty states.
4. `npm run publish`: it checks the extension, forks `raycast/extensions`
   under your account and opens the pull request. Answer the review in that
   pull request; a new `npm run publish` updates it.

Keep `CHANGELOG.md` current; the store shows it. Raycast fills the
`{PR_MERGE_DATE}` marker in it when the pull request merges.
