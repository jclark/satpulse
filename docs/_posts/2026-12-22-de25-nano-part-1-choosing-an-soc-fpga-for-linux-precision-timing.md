---
title: "DE25-Nano part 1: choosing an SoC FPGA for Linux precision timing"
date: 2026-12-22 11:10:00 +0700
series: de25-nano
header:
  teaser: /assets/images/de25-nano-board.jpg
gallery:
  - url: /assets/images/de25-nano-box.jpg
    image_path: /assets/images/de25-nano-box.jpg
    alt: "The DE25-Nano box"
    title: "The DE25-Nano box"
  - url: /assets/images/de25-nano-board.jpg
    image_path: /assets/images/de25-nano-board.jpg
    alt: "The DE25-Nano board"
    title: "The DE25-Nano board"
---

My [Terasic DE25-Nano](https://www.terasic.com.tw/cgi-bin/page/archive.pl?Language=English&No=1384) arrived a month ago.
Since then I have been spending a lot of time exploring its capabilities.
I will have many exciting things to share,
but much of it is still cooking,
and there is way more than will fit in a single blog post.

{% include gallery %}

So I'm going to make this into a series.
In this post, I want to talk about why I chose the DE25-Nano.

{% include series.html %}

I know of no SBC (other than the Raspberry Pi CM4/CM5, which isn't strictly an SBC)
that is actually designed to support external timestamping.
If an SBC works it is mostly a matter of luck.
Multiple things have to align:

1. it has to use an Ethernet MAC with a Linux driver that supports external timestamping
2. the SoC has to mux the signal that the MAC uses for this onto a physical ball
3. the board has to connect that ball onto a physical pin on its GPIO header

Many SoCs use a Synopsys Ethernet MAC; this uses the stmmac Linux driver
which supports external timestamping.
But they fall down at step 2 or 3.
Indeed the only board I found where this worked was the [FRDM-IMX8MPLUS]({% post_url 2026-11-20-nxp-frdm-imx8mplus-as-a-ptp-grandmaster %}).

You have probably heard of FPGAs.
Until I started looking into them a bit,
I thought they were basically just hardware accelerators you could program for things like AI or crypto.
But it turns out that there is another kind of FPGA called an SoC FPGA,
which in effect combines an SoC with an FPGA in a single chip.
Furthermore, there are SoC FPGAs where the SoC half can run normal Linux.
What makes these interesting is that the SoC side is deeply integrated with the FPGA side.
In particular, the SoC has signals connected to the FPGA
and how these signals are routed to the pins on the board
can be controlled by the FPGA design.

My idea then was to look for an SoC FPGA board which

- is inexpensive
- has an SoC that
   - runs Linux
   - has reasonably performant ARM cores
   - has a gigabit Ethernet MAC with Linux support for PTP external timestamping
- has a gigabit Ethernet PHY connected to the SoC MAC
- has lots of GPIO pins

There are two big players in the FPGA space: Altera and AMD.

Altera is an offshoot from Intel,
and Intel have been much stronger than AMD in their support for precision timing.
Altera have the Agilex 3, 5, 7 and 9 ranges covering low to high end.
The Agilex 3 and 5 are the most recent.
They come in both FPGA and SoC FPGA flavours.
The Terasic DE25-Nano is the cheapest Agilex 5 SoC FPGA board,
and it meets all our criteria:

- runs Ubuntu 22.04
- has 4 ARM cores (2 x A76 and 2 x A55)
- has a Synopsys Ethernet MAC
- has a Gigabit Ethernet PHY
- has 2 x 40-pin GPIO headers

There are cheaper Agilex 3 boards, but they are FPGA-only, not SoC FPGA boards.

The DE25-Nano costs $250 directly from Terasic in Taiwan.
They have a lower academic price also.
The price seems remarkably low:
the listed price for just the Agilex chip alone from DigiKey is almost twice the price.

The closest AMD alternatives are the Kria KV260 and KR260
(V is for vision, and R is for robotics).
The KV260 is $300, and the KR260 is $450 from DigiKey
(although neither are in stock).
The KV260 is rather lacking in GPIO pins.
The KV260 and KR260 are part of the Zynq UltraScale+ family,
which is built on a much older process node than Agilex 3 and 5.
The UltraScale+ is built using the TSMC 16nm node, which dates from around 2015,
whereas the Agilex 5 is using the Intel 7 node,
roughly equivalent to TSMC 7nm.
This makes a big difference for the SoC side:
the ARM cores are much slower (4 x A53).
But the real deal-breaker is that the MAC is the Cadence GEM,
and its Linux driver has no support for external timestamping.

I am happy to report that I have the DE25-Nano running very nicely as a PTP grandmaster.
But bringing it up has been a lot of work,
and considered purely as a PTP grandmaster there are [better solutions]({% post_url 2026-11-02-beagley-ai-as-a-ptp-grandmaster %}).
However, it turns out that it is possible to use the FPGA to do amazing things
(well, they amazed me at least),
which go far beyond what I had contemplated.
Stay tuned for future parts in the series!

