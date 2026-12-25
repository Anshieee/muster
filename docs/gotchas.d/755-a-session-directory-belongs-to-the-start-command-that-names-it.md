# A session's directory belongs to the start command that names it

A name is changed by a rename and reused after a session ends, so it cannot say
which files are whose. Every directory the terminal driver kept was named by a
hash of the name, and a renamed session lost all of them while it ran (#755).

Moving them is not an answer: the running agent holds the old absolute paths. The
command a session was **started with** holds them too, stays through a rename and
a restart, and is there for sessions that were already running. So it is the key
(`sessiondirs.go`).

The rules a new per-session directory must follow:

- **Name it in the start command.** A directory no start command names is swept.
  `<root>/<id>` as a path in an argument or a variable is enough, and its root
  goes in `dirRoots`.
- **One id per create** (`claimDirID`): the name's hash when nothing is there,
  random otherwise. Never remove or rebuild what is found under a name.
- **Read every pane** of the session, on its own server.
- **Match the directory's own name**, not the whole path: the multiplexer quotes
  and escapes the command it gives back.
- **Remove only on a complete answer.** Every server read, every listed session
  in it. A close reads **before** the kill: afterwards the command is gone, and
  the name may already be another create's.
- **Hold the id until the create returns.** The directory is written before the
  session exists, so nothing names it yet.

A pane closed with another window left open takes its start command with it, and
the directories are swept with it.
