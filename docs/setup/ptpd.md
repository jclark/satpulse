---
title: SatPulse's PTP server
---

## Conformance

With the settings below, SatPulse's PTP server conforms to the Delay Request-Response Default PTP Profile of IEEE 1588-2019. {% include new-in.html version="0.4" %}
Within that profile, it is a master-only ordinary clock, using the end-to-end delay request-response mechanism, two-step, over UDP/IPv4 multicast.

Conformance needs these settings in `[ptp.server]`:

* `ptpMinorVersion = 1`.
  This is the default except on the CM4 and CM5, whose PHY does not timestamp PTPv2.1 messages.
* `initialListen = true`.
  The server then waits 6 to 8 s in the LISTENING state before it starts sending, as the profile requires.
  By default it starts sending at once, as ptp4l does with `BMCA noop`.
* `clockIdentityVersion = 1`.
  This is the default when `ptpMinorVersion` is 1.
  The server then derives the clock identity from the MAC address as IEEE 1588-2019 specifies.
  With `clockIdentityVersion = 0`, it derives it as IEEE 1588-2008 did, which is what ptp4l does.

The server always advertises a UTC offset of 37 s, marked valid, with no leap second pending.
The profile requires these values to be traceable to a source of UTC.
They are traceable to the authorities that define UTC:
leap seconds end on 20 May 2027 (CGPM Resolution 5, 2026), and IERS Bulletin C has announced none at the end of 2026,
so TAI - UTC stays at 37 s.
