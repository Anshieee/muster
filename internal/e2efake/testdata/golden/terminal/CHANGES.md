# Why each golden reads as it does

One line per golden: file, SHA-256, reason. A changed golden needs its new hash and a
new reason, or `TestGoldenReasons` fails.

echo_once.json c9147519a979e60198c9364124f20747769ecee857c7b904efc1a7b7cee3129f first recording: one user entry and one assistant entry
echo_none.json db7d687253f9001a35c57c6aaf3ca3f5a05dc41c58e964e40e04cdbe0e45494a first recording: the engine never wrote the sent message, so the record has no user entry (expected failure)
echo_late.json 2f37a783a9899539abcaf6f5bc466ff7c75d3cd25305969c7405b38904dbff39 first recording: the engine wrote the sent message after its answer, and the record keeps that order (expected failure)
echo_twice.json 53e48451f8ec7bf20ecd41d51b8ae6bb4c75f222aea59e270c0c09f484f6a554 first recording: the engine wrote one row twice under one uuid and the record holds both (expected failure)
send_idle.json c9147519a979e60198c9364124f20747769ecee857c7b904efc1a7b7cee3129f first recording: a send to an idle session
second_send.json 05a8fb4d1b9add8ad7080535d862dfd144a68de450f9f70c3d17e01031e628b5 first recording: two exchanges in order
send_after_error.json 4620a6eed09bfc7e3483f39d8c3aaaf0edf5245c23191a2469b8fbfa9d25da18 first recording: the refused turn is a system entry with the runtime's category, and turns leaves it out
tool_call.json b3b97f910c31fd0c6de79fae76ec5f34d7e5dbeb8270a11fa89c1414e0af7dc5 first recording: the call and its result are one completed entry
question_respond.json 1fd0af14df8c78b2f6177f29bf38a7d011bf2596edecd6959a64d1e88c6a8f02 first recording: the question is the runtime's own call, completed by the answer, then the reply
permission_respond.json 6283ee181af45fcf43587745a7c2024a35b4ca3565b06629482693a3b2f3bf24 first recording: the exchange after the ask was answered; the scenario has no tool call to record
interrupt.json 7cdba2dfabce302322a4ea436c891e47b513f052975d905f98db194365dd2101 first recording: the words still streaming at the cut are not in the record, the marker row is left out, and the next exchange follows
close.json c9147519a979e60198c9364124f20747769ecee857c7b904efc1a7b7cee3129f first recording: the last reading before the session was closed
