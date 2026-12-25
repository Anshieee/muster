# The permission and plan dialogs have text rows too, and only the cursor says so

A permission dialog after `Tab` on `Yes` or `No`, and the plan approval dialog's
`Tell Claude what to change`, take typed text. Measured with a stub model on
2.1.358 (and the two refusals and answers again on 2.1.352):

- no footer or label says the row has focus once it holds text. The one signal
  is the drawn cursor: a one-cell run of reverse video on the highlighted row,
  or on a continuation row when the text wraps. Seen the same in the dark, light
  and both ANSI themes, and on no unfocused row;
- a digit is typed into the row; one `Up` leaves it, also over several lines,
  and from the first row it wraps to the last;
- an empty permission row's digit, pressed from elsewhere, answers `Yes`/`No`.
  The empty plan row's digit only moves the highlight there;
- an approval chosen elsewhere on the plan dialog takes the typed words with it;
  `No` on the permission dialog does not take the `Yes` row's words;
- once the highlight leaves, a filled `Yes, …` row reads like a listed option.

So: judge "a key would be typed" by the cursor, not by the label, and never quote
a `Yes`/`No` row past its first word.

To reach the plan approval dialog with a stub model, the plan has to be a file:
the plan tool's error names the path, and the stub writes it and calls again.
