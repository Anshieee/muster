# The runtime draws a question card in two designs

The driver was written against one card: `←  ☐ <header>  ✔ Submit  →`, a
`Type something` row and a `Chat about this` row. Builds 2.1.352 to 2.1.358,
against a stub model, draw another one, byte for byte alike across them:
`Ask · <header>` or `Ask  <tabs>  Submit`, a `Type something else` row, no chat
row, and an unnumbered `Submit`/`Next` row ending a multi-select question's
boxes. A new wording on one build is not evidence that the build introduced it,
and a corpus of one design does not show the other one is gone.

What differs where keys are sent, all measured:

- the multi-select hint is `space to toggle · esc to cancel`, and with the
  highlight on the free-text row a single question's reads `enter to submit`,
  wrapped and without its leading arrows on a narrow pane;
- a lone multi-select question has no review screen: `Right` from a box only
  moves the highlight to the `Submit` row, and `Enter` there hands it in;
- the review screen has no `Ready to submit your answers?` line;
- an answered tab is marked `✔`, not `☒`;
- no preview pane: the runtime refuses a question that carries previews.

Probe with the runtime itself and a stub model
(`788-a-real-screen-can-be-recorded-without-a-model.md`), and type into the
field at more than one width: the two footers that broke first only show there.
