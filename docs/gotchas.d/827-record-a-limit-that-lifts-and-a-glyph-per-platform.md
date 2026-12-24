# Recording a usage limit: the title request takes the refusal, and a short reset gives the screen after it

Additions to `788-a-real-screen-can-be-recorded-without-a-model.md`, from muster#827.

- The runtime sends a request of its own to title the session, with the prompt
  text and **no tools**. A stub that refuses "the first request holding this
  word" spends its one refusal there, and the real turn is answered normally.
  Refuse only requests that carry tools.
- After a refusal the runtime does not call the API again until the reset time,
  so a second prompt gets the same notice. For "a notice with agent output below
  it", set the reset about 45 seconds ahead and wait: it continues by itself and
  draws the answer under the old notice. That took under four minutes.
- A glyph the runtime draws may differ by platform (`⏺` on macOS, `●` on Linux
  for the response bullet), and the same glyph may be chrome on the same screen
  (`● high · /effort`). A recording from one platform does not settle the other,
  and replacing one glyph with the other does not reproduce the chrome.
