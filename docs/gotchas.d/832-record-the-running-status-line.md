# Recording a running status line: hold the stub, and record both motion settings

Additions to `788-a-real-screen-can-be-recorded-without-a-model.md`, from muster#832.

- A running turn is recorded by having the stub not answer a request that carries
  tools. Send no response at all for the bare status line; send `message_start`
  and one delta, then nothing, for the line with the elapsed time and tokens.
- The runtime's `prefersReducedMotion` setting changes the status line's glyph to
  `●`. Under it an unchanged screen is normal: no frame animates, and before the
  first reply only the elapsed time, once it appears, moves.
- A tool is running long enough to record when its command sleeps and is allowed
  with `--allowedTools`. Compaction is `/compact` after one answered turn.
- A socket path over about 100 bytes starts no server and records empty
  captures. Keep the scratch `TMUX_TMPDIR` and `-L` name short.
