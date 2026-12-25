# A report kept under a session name is believed only for the session started under it (#838)

The terminal driver keeps how a session is confined in a file under a hash of
its name. A confined session that ended by itself left the file behind, and a
shell opened by hand under the same name was listed as confined, also after a
restart, for as long as it lived.

The start time cannot settle it the way it does for saved status (#771): the
report is written before the session exists. What does is the **start command**
of the session's pane, which names the private directory (`TMPDIR`, the profile
path). The call that makes the session sets it, so there is no second write that
can fail, it stays through a rename and a restart, and sessions already running
carry it.

The rules new per-session directories must follow:

- **A read** of what is kept under a name asks the session, not the name
  (`sandboxStatesFor`). `sandboxStateFor` is only "what the file says".
- **Read every pane.** Someone who attaches and opens a window makes another
  pane the active one, and the listing shows that one.
- **Match the directory's own name**, not the whole path: the multiplexer quotes
  and escapes the command it gives back.
- **Keying a directory by something else than the name** (#755, a rename) can
  take the key from the same place.
