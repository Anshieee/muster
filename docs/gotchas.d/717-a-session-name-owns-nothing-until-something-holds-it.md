# A session name owns nothing until something holds it

Every per-session directory the terminal driver keeps is named after the session
name, and the multiplexer takes a name only at `new-session`. Before that, two
creates can resolve one name, so a cleanup "by name" could remove another
session's files (#717).

A create now holds its resolved name until it returns (`claimName`). A new
per-session directory must be dropped, kept and swept the way the existing three
are, and added to `clearNameLeftovers`.

Holding a name had a cost worth remembering: a second create with the same
idempotency key stopped being refused as a duplicate and was numbered instead.
The key has to be held as well (`holdKey`), and anything else that relied on the
multiplexer refusing a duplicate name has the same exposure.

Rename is not covered: it leaves the directories under the old name (#755).
