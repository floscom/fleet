---
name: fleet-headless
description: Keep a Mac of the fleet awake for good, lid closed or not, with `fleet headless` (macOS pmset). Use when the user says "make this Mac headless", "run it 24/7", "it must not sleep", "keep it running with the lid closed", "let it sleep again", or when agents on a Mac stopped or became unreachable because it went to sleep.
---

# Headless Macs

```sh
fleet headless              # what is set now; no sudo, safe to run
fleet headless on           # never sleep: sudo pmset -a disablesleep 1
fleet headless on --timers  # also sleep, display and disk sleep to never
fleet headless off          # sleep again; puts back what --timers replaced
```

macOS only. The setting survives reboots and stays until `headless off`.

- **Turn it on or off only when the user asks.** It changes the whole
  machine. If agents stopped because a Mac slept, say so and name the
  command.
- **It needs sudo.** Your shell has no terminal for the password, so `on`
  and `off` fail unless sudo needs none there. Don't ask for the password
  or work around it: give the user the command to run in a terminal on
  that Mac.
- **This machine only.** There is no `-H`. For another Mac
  (`fleet machines`), the user runs it there.
- Tell the user that a closed Mac that stays awake gets warm and drains
  its battery: keep it on power and where it can cool.
- While agents work, the daemon already holds a Mac awake (`stay_awake`),
  except a closed laptop on battery. Headless is for the rest.
- The daemon of `fleet service install` starts at login: after a reboot
  somebody logs in once, or the Mac logs in automatically.
