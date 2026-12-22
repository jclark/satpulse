---
title: "DE25-Nano part 3: PTP grandmaster"
date: 2026-12-23 06:50:00 +0700
series: de25-nano
---

The basic concept does work as I had hoped:
in the FPGA design you can wire up the relevant SoC signals to FPGA pins
that are exposed on the GPIO header.

One of the SoC's UARTs is wired up to the serial console,
which is accessible via a USB C connector.
The other UART can be wired up to the GPIO header,
so that it can be used for connecting a GPS module.

An important and unusual feature of the PTP hardware
is that it supports cross-timestamping:
this allows the PTP hardware clock and the system clock
to be synchronized with accuracy in the nanoseconds.
Unfortunately, the mainline driver has a limitation
that cross-timestamping cannot be used with external timestamping.
I believe this can be fixed.

My [de25-nano-debian](https://github.com/jclark/de25-nano-debian) repo includes all the details of how to set things up.
In this post, I want to focus on the two things that were a big surprise to me.

{% include series.html %}

## External PHC clock

![DE25-Nano with a 10 MHz signal from a BG7TBL FDIS-2 OCXO frequency standard wired to its GPIO header](/assets/images/de25-nano-10mhz.jpg)

The biggest surprise is that it turns out to be possible to have the PTP hardware clock
be driven by an external 10MHz oscillator.
This is a capability usually found in only high end Ethernet cards for timing,
such as the Intel E810-XXVDA4T, which sells for about $1,000.
It is useful in two ways.
First, it allows the PHC servo to smooth out the jitter in the GNSS PPS signal.
Second, it allows the PTP grandmaster to support holdover.

There are quite a number of moving parts in getting this to work.

* The SoC has a clock input port from the FPGA that can be used to supply a clock signal to the Ethernet MACs.
  The HPS image has to enable this.
* The Ethernet MACs in the SoC need a 400MHz clock,
  which they usually get from the SoC's 25MHz crystal.
  The Agilex 5 contains a number of PLLs;
  these are hardware blocks that can be used to convert between two clock frequencies.
  The FPGA design configures a spare PLL with its output going to the clock input on the SoC,
  converting from 10MHz to 400MHz.
* The device tree property `altr,f2h_ptp_ref_clk` on the node for an Ethernet MAC
  says whether that MAC should get its clock signal from the FPGA port.
  When the property is present, the driver configures the relevant register
  (TSN_GLOBAL).
  This register is in a region protected by the ARM firmware (TF-A),
  and the kernel can only modify it by going through the firmware.
* Pins 1 and 3 on both headers are the preferred pins for connecting to a PLL.
  The user specifies which pin to connect using the de25-fpga script.
  The script writes a device tree overlay including the `altr,f2h_ptp_ref_clk` property
  as well as a text file with the selected pin.
* The FPGA design includes a clock controller block with a register that selects the input pin.
  When this register is written, it checks the specified pin actually has a 10MHz signal on it.
  If so, it connects that pin via a mux to the PLL input.
  If not, it falls back to a 10MHz signal derived from the FPGA system clock.
* The U-Boot boot script reads the text file and writes the selected pin
  to the selection register in the FPGA clock controller.
  It then applies the device tree overlay.

To make this work electrically, you need an oscillator that produces a 3.3V logic-level square wave,
with the signal switching between 0V and 3.3V.
Most lab 10MHz sources output a sine wave centered around 0V,
with power specified in dBm into 50 ohms.
You can't plug these in directly.

But there are a few suitable sources available. I know of three:

- BG7TBL FDIS-2 OCXO available from
[Taobao](https://item.taobao.com/item.htm?id=989077815981) (login required)
and other resellers: this comes in a 5V version as well as a 3.3V version,
so make sure you are getting the latter; you can also choose between SMA and BNC connectors.

- The [tinyGTC](https://www.tinydevices.org/wiki/pmwiki.php?n=TinyGTC.Homepage) contains a TCXO
and has a 3.3V logic-level output that can be configured to produce a 10MHz signal;
it can also be GPS-disciplined, but that isn't really what you want in this case.
This isn't really a sensible choice for production, but is convenient for testing.

- [Leo Bodnar GPSDOs](https://leobodnar.com/shop/index.php?main_page=index&cPath=107)
produce 3.3V logic-level square waves.
The LBE-1421, which has two outputs, is potentially a great option because it can
produce a PPS output as well as 10MHz, but it produces very strange NMEA,
which SatPulse cannot handle.

## Bugs

Since the NXP FRDM-IMX8MPLUS uses the same stmmac driver that is used by the MAC on the DE25-Nano,
I was naively expecting that no driver changes would be needed.
But it turned out that this was very much not the case,
and this is because stmmac is very much not your average MAC driver.

Synopsys is the world's largest EDA tools vendor.
Their main secondary business is silicon IP: building blocks that chip designers can incorporate into their designs.
This product range is called DesignWare.
One of these building blocks is for an Ethernet MAC; it originated from InSilicon,
which Synopsys purchased back in 2002.
It was initially for Gigabit MACs (which were cutting edge at the time), so it was called GMAC.
The stmmac driver was initially developed starting in 2007
at STMicroelectronics (STM), as the Ethernet driver for an STM SoC that used the Synopsys DesignWare GMAC.
Subsequently it evolved into being a generic driver for all DesignWare GMACs.

In the Linux driver, there is some stuff that is specific to each SoC:
this is split into a separate glue driver that instantiates stmmac appropriately for that SoC.
For Agilex 5, the glue driver is dwmac-socfpga.
Cross-timestamping is handled in the glue driver.
As of Linux 7.4, there are no fewer than 35 separate glue drivers.

Another dimension of complexity is that the original GMAC has evolved into a product line:
there is EQOS (GMAC4/5), which adds quality of service amongst other things,
XGMAC, which adds 10G support,
and XLGMAC, which is an enterprise product with 100G support.
The FRDM-IMX8MPLUS uses EQOS,
whereas the DE25-Nano uses XGMAC.
This is a bit surprising since it has only a 1Gb PHY on board.
It is not obvious to me why XGMAC was chosen for Agilex 5:
it supports TSN and 2.5G (via the FPGA fabric),
which are two important features of XGMAC,
but EQOS also supports these.

Within each product, there are also different IP versions.
There are also different options which vendors can choose when they synthesize the design.
So overall I think it is fair to say that stmmac supports a greater diversity of hardware
than any other Ethernet MAC driver in the Linux kernel.

The bugs are in two main places:
the dwmac-socfpga glue driver and the XGMAC support.
I have submitted patches for everything upstream.
I won't describe each problem in detail: you can read the linked submissions if you are interested.
Most of these bugs are things not working at all,
rather than things failing occasionally:
the driver had code (often copied over from other products),
but it had apparently never actually been tested on the relevant hardware.
These have now all been accepted upstream apart from the TF-A patch.

* Wiring up the SoC signals
  * [net: stmmac: dwmac-socfpga: route the auxiliary snapshot trigger from the FPGA](https://lore.kernel.org/all/cover.1797033254.git.jjc@jclark.com/)
* External timestamping
  * [net: stmmac: xgmac: deliver external timestamp events](https://lore.kernel.org/all/cover.1797505982.git.jjc@jclark.com/)
  * [net: stmmac: dwmac-socfpga: complete cross-timestamp on ATSNS](https://lore.kernel.org/all/20261211123621.939253-1-jjc@jclark.com/)
* Periodic output
  * [net: stmmac: xgmac: fix disabling flexible PPS output](https://lore.kernel.org/all/20261205092716.17734-1-jjc@jclark.com/)
  * [net: stmmac: xgmac: fix flexible PPS outputs 1-3 before core 3.20](https://lore.kernel.org/all/20261217120421.1533890-1-jjc@jclark.com/)
* External PHC clock
  * [net: stmmac: dwmac-socfpga: fix FPGA PTP clock select on Arria 10 and later](https://lore.kernel.org/all/20261213131847.1084001-1-jjc@jclark.com/)
  * [fix(intel): allow TSN_GLOBAL access on Agilex 5](https://review.trustedfirmware.org/c/TF-A/trusted-firmware-a/+/57900) (TF-A)

I would not have been able to fix these bugs without AI assistance.
The current generation of AI coding assistants is astonishingly good at finding and fixing kernel bugs.
They can do it with very little human assistance.
But turning the initial fix into a high-quality patch suitable for submission upstream,
and successfully shepherding the patch through the review process
without making too much of a fool of oneself
takes significant time, effort and skill.
This deserves a post of its own.

A big thank you to the stmmac maintainer, Maxime Chevallier, for his heroic efforts
in maintaining this thing,
and to the hugely overworked netdev maintainers.

## What's next

There is still lots more to come in this series.
In the next post, I will build my own PTP hardware clock in the FPGA:
sort of a cross between a [NetTimeLogic PPS Analyzer](https://www.nettimelogic.com/tools-pps-analyzer.php) and an [OCP Time Card](https://github.com/Time-Appliances-Project/Time-Card).
