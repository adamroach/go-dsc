# Legacy implementation (`../dsc-alarm`)

An unfinished C++/Perl implementation (2009-2014) in a Subversion checkout. BSD 2-Clause, copyright Adam Roach.
It isn't on every machine (absent from the Mac on 2026-12-27).

**Don't copy `dscd/scripts/`**: it contains live IFTTT keys, email addresses and phone numbers.

- `dscd/It100.{h,cpp}`: serial link, enums, framing. `Command.{h,cpp}`: one class per command (~5,500 lines, most of the
  protocol knowledge). `CommandProcessor.{h,cpp}`: local TCP socket (port 53280) for tools and the keypad.
- `dscd/Config.{h,cpp}`, `dscd.conf.dist`: INI config: `[main]` (device, baud, sync_time, port, shell), names for zones (64),
  partitions (8), users (42), wireless keys and keypads, access codes per partition, syslog, event scripts.
- `dscd/scripts/`: Perl event handlers (zone checks, motion lights, IFTTT, growl).
- `web-keypad/`: CGI keypad with PK5500 images.
- `notes.txt`: home-automation ideas (HVAC rules from zone and arm state). Application ideas, not library scope.

`TODO.txt` lists problems to avoid; all are handled here:
- sync the baud rate and drain the serial buffer on startup
- answer when the panel asks for an access code
- sync the time periodically
- reload config on SIGHUP
- 100% CPU when the serial device disappears: handle the loss and reconnect
- 826 and 828 were broken: the old enum called them `RESTORE`/`RESTORED`
