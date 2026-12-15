---
title: BeagleBone AI-64 as a PTP grandmaster
date: 2026-12-15 13:45:00 +0700
header:
  image: /assets/images/beaglebone-ai-64-gps.jpg
  teaser: /assets/images/beaglebone-ai-64-gps.jpg
---

In an [earlier post]({% post_url 2026-11-02-beagley-ai-as-a-ptp-grandmaster %}),
I wrote about using the BeagleY-AI as a PTP grandmaster.
Since then I also tried out the BeagleY-AI's older brother,
the [BeagleBone AI-64](https://www.beagleboard.org/boards/beaglebone-ai-64),
and I can report that it also works.

Its SoC is the TI [TDA4VM](https://www.ti.com/product/TDA4VM),
which uses the same Jacinto 7 architecture as the AM67A in the BeagleY-AI.
It has dual Cortex-A72 cores at 2.0 GHz compared to
the BeagleY-AI's quad Cortex-A53 cores at 1.4 GHz.
It is available from [DigiKey](https://www.digikey.com/en/products/detail/beagleboard-by-seeed-studio/102110646/15929655) and [Mouser](https://www.mouser.com/en/ProductDetail/BeagleBoard-by-Seeed-Studio/102110646).

It has several advantages compared to the BeagleY-AI:

- much better single-core performance (a bit better than Raspberry Pi 4);
  this translates into better PTP server performance: it can timestamp received delay requests and transmitted sync messages (as measured by ntpperf -D/-N) at 17k/s and 7.5k/s as compared to 10k/s and 4k/s for BeagleY-AI
- 4 PRUs (programmable real-time units); these are small real-time cores with predictable timing;
  TI does not officially support these on the TDA4VM, but they appear to be available on all BeagleBone AI-64s
  (the PPS input goes via the PRU subsystem)
- PPS output (periodic output) available on a header pin (P8.19), without the need for a breakout board
- 16 GB eMMC on board
- big heatsink fitted; the PHC is noticeably steadier, which is probably attributable to this

But it has two major disadvantages:

- more than twice the price ($189 at DigiKey)
- the GPIO headers are Dupont 2.54mm female headers, in the BeagleBone cape form-factor;
  so there is no possibility to use Raspberry Pi HATs, cases or other accessories

It has an M.2 E-key slot for wifi instead of the BeagleY-AI's onboard wifi, which is 2.4GHz only.
The E-key slot is PCIe with one lane, so it could be used for an NVMe drive with an adapter.

As with the BeagleY-AI, very little was needed to make this work:
just a couple of device tree overlays,
[one](https://github.com/beagleboard/BeagleBoard-DeviceTrees/pull/126) for the PPS pins
and [one](https://github.com/beagleboard/BeagleBoard-DeviceTrees/pull/125) for the UART.
These are now in the BeagleBoard kernels,
so all you need is the "BeagleBone AI-64 Debian 13 v7.3.x-k3 IoT" image from [bb-imager](https://www.beagleboard.org/bb-imager),
dated 2026-11-24 or later.
If you already have an older 7.3 image, `sudo apt update && sudo apt upgrade` will bring them in.
(They are not in the image that uses TI's 6.12 kernel.)

To enable the overlays, edit `/boot/firmware/extlinux/extlinux.conf`,
uncomment the `fdtoverlays` line under `microSD (default)`,
and change it so that it looks like this:

```
    fdtoverlays /overlays/k3-j721e-beagleboneai64-uart-uart2.dtbo /overlays/k3-j721e-beagleboneai64-cpts-extts2-p8_15.dtbo
```

The first overlay enables a UART on P9.24 (TX) and P9.26 (RX), which shows up as `/dev/ttyS0`;
this disables the I2C bus that the base device tree puts on those pins.
The second connects P8.15 to timestamp channel 2 of the Ethernet PHC.
If you also want PPS output on P8.19,
use `k3-j721e-beagleboneai64-cpts-extts2-p8_15-perout0-p8_19` instead of the second overlay.

A GPS receiver would be wired as follows:

| Receiver | AI-64 pin |
|---|---|
| VCC (5V) | P9.7 or P9.8 |
| GND | P9.1 or P9.2 |
| PPS | P8.15 |
| TX | P9.26 |
| RX | P9.24 |

The P9 header is rather confusing.
Unlike P8, which is 2x23, P9 has 2x25 positions:
there are four extra pins, E1 to E4, taking the first two positions in each row at the P9.1 end,
so P9.1 and P9.2 are in the third position rather than the first.
When I first wired it up, I counted from the end of the header,
so every P9 connection ended up four pin numbers short:
ground was on an E pin, 5V on P9.4 (which is 3.3V), and TX and RX on P9.22 and P9.20.
Note also that you should use P9.7 or P9.8 for 5V rather than P9.5 or P9.6,
since P9.5 and P9.6 are live only when the board is powered from the barrel jack.

In `satpulse.toml`, the `[phc]` section needs `interface = "eth0"` and `channel = 2`,
without specifying `pin`.
The serial device is `/dev/ttyS0`, so the SatPulse instance will be `satpulse@ttyS0`.
