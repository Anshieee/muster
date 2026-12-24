# A question card's free-text row is a text field, on every key

A key sent while the highlight is on the free-text row does not do what it does
on the rows above. Measured with a stub model on both card designs (builds 2.1.330
and 2.1.358):

- a digit is typed into the row, empty or filled. The option list changes, so
  "the nonce changed" read as an answered question and the model got nothing;
- `Space` is typed too: the lead key of "accept the highlighted option" put a
  trailing space on the person's answer;
- below the field (the chat row, `Submit`) a digit does nothing;
- one `Up` leaves the field, also from several lines of text. On the first design
  that redraws the lines as one, so the row's words change once more;
- from a listed row, the digit of a **filled** free-text row hands its text in;
  the digit of an empty one only moves there;
- on a multi-select card the empty row's digit only ticks its box;
- on the second design a listed option chosen while the row holds text passes
  that text along as notes, wherever the highlight is.

So: find the row by position (above the chat row, or last), not by its
placeholder, and judge "answered" by the question, never by the nonce alone.
