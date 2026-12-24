# 792: the account list reads files, and the default is recorded before it is used

## Context

A machine can hold several account folders (ADR 790), and a client had no way to see them: the
credentials view names the machine's own sign-in only. It needs the accounts, their state, the
sessions on each and which one new sessions should use.

## Decision

`GET /v1/runtimes/{runtime}/accounts` and `PUT …/accounts/default`, beside the credentials view and
not inside it.

- **A route of its own.** Counting sessions takes a listing, and the runtimes read is meant to stay
  cheap. Clients of the credentials view keep the rows they had.
- **No runtime program is run.** State comes from each folder's state file, from its sign-in file
  where the platform keeps one, and from the usage-limit block already held for that credential.
- **The id is the folder's name**, and `_primary` for the machine's own sign-in, which no folder can
  be called. A client treats both as opaque.
- **A session is counted by the folder it was started on**, recorded on the session itself. A token
  handed to a session with no folder binds it to the token, not to an account.
- **The default is written and listed, and a create does not read it yet.** Applying it needs the
  session to keep its account through a resume, which is muster #795. Applying it here alone would
  let a resume follow a changed default onto another account.

## Alternatives rejected

- **More rows in the credentials view.** A row there is a sign-in's plan figures, grouped by address;
  an account has to be listed before it has any.
- **The runtime's own status command per folder.** It is the runtime's word, but it starts a process
  per account on a read, and answers only after a while.
- **Count by the credential's digest alone.** A session handed a token and a folder would count on
  nothing, and removing that folder would break it.

## Limits

- A sign-in revoked elsewhere reads `ok` until a session is refused on it.
- A refused account reads `sign-in-required` after a new sign-in until a session on it is served.
- Outside Linux a new sign-in of an account folder is read from its state file, which the runtime
  also writes for other reasons: a session mid-turn can end the block of an account still refused.
  The machine's own sign-in is measured on its state file on every platform, as before.
- Outside Linux that time is the newer of the folder's state file and its sign-in file (muster
  #794), so there a refusal ends on that route only when it is later than the one recorded, never
  merely different: removing one file must not count. A sign-in restored there with an older time
  does not count either: that block ends when a session that stood on the sign-in screen works again.
- The machine's own sign-in with no account named reads `unknown`. With an account named and, on
  Linux, no sign-in file, it reads `sign-in-required` even if a token in the environment signs a
  session in.
- Two folders made by hand and signed in to one address are two accounts.
- The id and digest name a folder, not a person: after a sign-in as somebody else they mean that
  person.
- The session count is no protection against a session that is not sandboxed: it can change its
  own session option.
- On macOS a sign-in may be in the Keychain, so a missing sign-in file is not read as signed out.
- A session this service did not start is counted nowhere.
