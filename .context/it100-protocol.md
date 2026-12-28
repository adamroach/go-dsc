# IT-100 protocol

Authority: the DSC IT-100 Data Interface Module Developer's Guide (29007363R003, 2010), at `docs/it-100-user-manual-en.pdf`.
PDFs there are gitignored, so a fresh clone doesn't have it: ask the author. Read it with
`pdftotext -layout docs/it-100-user-manual-en.pdf -`. `protocol/messages.spec` lists every message and layout.
The manual's appendix C worked examples are golden frames in `protocol/frame_test.go`.

- Frames are ASCII: 3-digit decimal command + data + 2 hex-digit checksum + `\r\n`. The checksum is the sum of the bytes of
  command + data, truncated to 8 bits, in uppercase hex.
- Codes below 500 go application → IT-100; 500 and above come back (500 ack, 501 command error, 502 system error).
- Baud rates: 9600, 19200, 38400, 57600, 115200 (values 0-4 for `BaudRateChange`, 080).
- Factory baud reset: disconnect the Keybus, jumper DB9 pins 2-3, reconnect, wait for the LED to flash, remove the jumper → 9600.

Manual errata:
- It prints `0961h=015EB`, but that checksum is for an uppercase `H`.
- It lists Partition Ready as 626; the code is 650.
- It calls the time-stamp prefix "8-digit (hhmmMMDDYY)". The panel sends `hh:mm:ss `, which `protocol.Decode` skips.

Traps (the legacy code got some of these wrong):
- An ack (500) means the IT-100 got the command, not that the panel obeyed. The outcome arrives as events.
- The IT-100 doesn't buffer events while the application is down; only a status request recovers state.
- 826/828 are the wireless-key and handheld-keypad low-battery *restores*.
- 896/897 are Keybus Fault/Restore. Every status reply includes one.
- Code Send (200) carries **partition + code**: `200112348D`.
- Arm/disarm with code (033/040) need **6 digits**; pad 4-digit codes with `00`. `it100.Client` does.
- Each Key Pressed (070) must be followed by a break key, `070^`. A long press holds 1.5s before the break.
  `Client.PressKeys`/`LongPress` do this.
- Temperatures (561/562/563, 096) are 3 decimal digits of a byte whose top bit is the sign, -127..127 (spec kind `temp`).
  Sign-and-magnitude is inferred from the manual's range; unverified.
- Ring Detected (560) carries a 10-digit `hhmmMMDDYY` time.
- The status reply doesn't list Partition Armed (652); see status.md.

Observed on our panel (2026-12-10):
- Status reply order: `908`, `897`, ready/not-ready for partitions **1 and 2**, trouble LED per partition, nine `903` LED
  states, `609`/`610` for **all 64 zones**.
- Labels 1-67, 101-108 and 120-151 (107 in all), 32 characters, space-padded. Broadcasting them takes about 11s, with
  acknowledgements of other commands interleaved.
- **The labels are factory defaults** ("Zone    01", "System", "Partition 2"), so real names must come from config.
- The LCD arrives as one `901` at line 0, column 0, with all 32 characters.
- A door open gives `651` not-ready + `609`; closing gives `610` + `903` ready LED + `650` ready.
