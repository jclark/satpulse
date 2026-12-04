---
title: SatPulse's PTP server
---

## Conformance

With the settings below, SatPulse's PTP server conforms to the Delay Request-Response Default PTP Profile of IEEE 1588-2019, whose profileIdentifier is 00-1B-19-01-01-00. {% include new-in.html version="0.4" %}
Within that profile, it is an ordinary clock whose port is master-only by design, using the end-to-end delay request-response mechanism, two-step, over UDP/IPv4 multicast.
A master-only port ignores Announce messages, so the best master clock algorithm always makes it master.

Conformance needs these settings in `[ptp.server]`:

* `ptpMinorVersion = 1`.
  This is the default except on the CM4 and CM5, whose PHY does not timestamp PTPv2.1 messages.
* `initialListen = true`.
  The server then waits in the LISTENING state before it starts sending, as the profile requires,
  for `announceReceiptTimeout` Announce intervals plus a random fraction of one: 6 to 8 s with the defaults.
  It waits only at startup: loss of carrier is not treated as a fault, so the port stays master and resumes at once when carrier returns.
  By default it starts sending at once, as ptp4l does with `BMCA noop`.
* `clockIdentityVersion = 1`.
  This is the default when `ptpMinorVersion` is 1.
  The server then derives the clock identity from the MAC address as IEEE 1588-2019 specifies.
  With `clockIdentityVersion = 0`, it derives it as IEEE 1588-2008 did, which is what ptp4l does.

The derived clock identity starts with the OUI of the interface's MAC address.
A locally administered MAC address has no OUI,
so on such an interface conformance also needs `clockIdentity` in `[ptp]` set to an identity you have the right to use.

The server always advertises a UTC offset of 37 s, marked valid, with no leap second pending.
IEEE 1588-2019 9.4 and 8.2.4.3 require these values to be traceable to a primary reference that provides UTC.
The server takes them from the authorities that define UTC, not from the GNSS receiver:
CGPM Resolution 5 of 2026 ends leap seconds on 20 May 2027, and IERS Bulletin C has announced none at the end of 2026,
so TAI - UTC stays at 37 s.

## Kernel version

The server needs Linux 5.7 or later.
It binds its sockets to the network interface,
and before 5.7 the kernel allows that only with the `CAP_NET_RAW` capability,
which `satpulse-ptp.service` does not grant.

## Firewall

The server receives Delay_Req messages from clients on UDP port 319.
If a firewall blocks that port, clients cannot measure the path delay and never synchronize.

On Fedora, firewalld blocks it unless the `ptp` service is allowed:

```
sudo firewall-cmd --permanent --add-service=ptp
sudo firewall-cmd --reload
```

The `ptp` service opens UDP ports 319 and 320.
