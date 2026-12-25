# Recording a retry or API-wait row

Additions to `788-a-real-screen-can-be-recorded-without-a-model.md`, from muster#835.

- The API-wait row comes from a stream that goes silent (response headers, or
  `message_start` and one delta, then nothing) and shows after about a minute. A
  stub that sends no response at all did not produce it within two minutes.
- The retry row comes from an error status, a connection closed with no response,
  or a port nothing listens on. It shows from the third or fourth attempt.
- Start the runtime with a model other than its default for a 529: the default
  one gives up after a few and never draws the row.
- Record at 80 columns, the size a session is created at. Longer rows wrap, which
  a wider pane hides.
- A stub server started in the background of the recording shell is one of the
  jobs a bare `wait` waits for. Wait on the recording jobs' own ids.
