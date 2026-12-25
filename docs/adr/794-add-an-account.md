# 794: an account is signed in to in a hidden folder and listed only once proved

## Context

The service has to add an account by running the runtime's own sign-in in its own context. A
sign-in that is abandoned or fails must leave nothing, a second sign-in of one address must not
make a second account, sessions may be running on the account being signed in again, and on macOS a
runtime can put a sign-in in the system's keychain instead of the account's folder.

## Decision

- **Routes of their own**, `…/accounts/login`, beside the list. Not a parameter on the credentials
  sign-in: a service that does not know the parameter would sign in over the machine's own account.
- **The sign-in runs in a staging folder whose name begins with a dot**, inside the account folders.
  No reader of the folders can take it for an account, also after a restart; the sandbox already
  keeps sessions out of it; and listing it is one rename.
- **Listed only once proved**: the runtime reports the subscription and an address, the sign-in file
  is in the folder, a throwaway run answers, and the folder's state file names that address.
- **The sign-in's folder is on its command line**, not only in the staged environment file. That
  file is removed after 20 s, and a login shell slower than that would otherwise start the sign-in
  in the machine's own folder.
- **Where the sign-in belongs is read again after the proof.** The proof can take 90 s, and a
  sign-in by hand can land in that time.
- **The same address renews in place.** Only the sign-in file moves over the existing one. The id,
  the digest, the default mark and every session binding stay, and the state file, which running
  sessions rewrite, is not touched.
- **The machine's own address is refused**: replacing the machine's own sign-in is not an add, and a
  folder for it would be a second account of one person.
- **A duplicate that cannot be ruled out fails the add**: a state file that cannot be read is not
  one that names nobody.
- **One pending attempt for every holder of the grant.** Whoever with `credentials` posts while one
  waits gets that attempt and can finish it. The `add-account` line names who started it; each code
  handed over writes its own line naming who sent it.
- **The keychain is kept out by where the sign-in runs**, not by looking in it. On macOS the session
  server (or the service, when there is none) must be in the Background context, where a second
  folder's sign-in was measured to go to a file (#719); the operator's override does not apply. On
  every platform an account with no sign-in file in its folder is not listed.

## Alternatives rejected

- **The final folder with an "unproved" mark.** Every present and future reader would have to check
  it.
- **A staging folder outside the account folders.** The sandbox guards would not cover it.
- **Swapping whole folders to renew.** Sessions hold the path, and a new id would lose the default
  and the usage-limit records.
- **Searching or clearing the keychain.** The entry's name is the runtime's own detail.

## Limits

- Not exercised with a real sign-in: that the runtime writes the address into the new folder's state
  file by the time the proof ends, that a sign-in made in the staging folder works after the rename,
  that a running session keeps answering when its account is signed in again, and, on macOS, that no
  keychain entry appears.
- Should the runtime use the keychain despite the context, the add fails and lists nothing, but an
  entry may remain.
- The proof needs an answer from the model, so an account at its usage limit is expected to fail
  it (not measured): it can be neither added nor renewed until the limit lifts.
- On macOS a keychain entry left by an earlier sign-in by hand in an account's folder may outrank
  the renewed sign-in file (not measured).
- A session renewing its token at the instant of the replacement can write its own back over the new
  sign-in. The account stays one account, signed in.
- When somebody signing in by hand has stored the sign-in but the folder does not name the new
  address yet, the add still overwrites it.
- One address in two organisations is one account: the second sign-in replaces the first.
- A folder whose sign-in was ended with the runtime's own sign-out names no address, so signing that
  address in again makes a new account beside it.
- A renewed account that had been refused reads `sign-in-required` until a session on it is served
  (ADR 792).
- A crash between the rename and the audit line lists an account with no `add-account` line.
- An abandoned attempt's folder stays, unlisted, until it expires or the service next starts.
- There is no route to cancel an attempt.
