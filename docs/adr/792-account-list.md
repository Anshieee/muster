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
- On macOS a sign-in may be in the Keychain, so a missing sign-in file is not read as signed out.
- A session this service did not start is counted nowhere.
