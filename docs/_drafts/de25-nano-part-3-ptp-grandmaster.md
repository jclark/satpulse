---
title: "DE25-Nano part 3: PTP grandmaster"
---

The basic concept does work as I had hoped: in the FPGA design you can wire up the relevant SoC signals to FPGA pins
that are exposed on the GPIO header.

Two big surprises:
- external clock for PHC
- there are many kernel bugs

Mention cross-timestamping.

Mention wire up SoC UART also in HPS image.

Say all in the de25-nano-debian repo

## External PHC clock

Selectable clock in de25-fpga tool

Fabric changes to generate 400Mhz from 10Mhz clock

Needs 3.3V, square wave (you might be thinking maybe it would be handy to have a litle board to handle this, teaser for future board post)

![DE25-Nano with a 10 MHz signal from a BG7TBL FDIS-2 OCXO frequency standard wired to its GPIO header](/assets/images/de25-nano-10mhz.jpg)

## Fixing the bugs

How come there can be so many bugs

I have submitted patches upstream for everything.

* Wiring up the SoC signals
  * [net: stmmac: dwmac-socfpga: route the auxiliary snapshot trigger from the FPGA](https://lore.kernel.org/all/cover.1797033254.git.jjc@jclark.com/)
* External timestamping
  * [net: stmmac: xgmac: deliver external timestamp events](https://lore.kernel.org/all/cover.1796744156.git.jjc@jclark.com/)
  * [net: stmmac: dwmac-socfpga: complete cross-timestamp on ATSNS](https://lore.kernel.org/all/20261211123621.939253-1-jjc@jclark.com/)
* Periodic output
  * [net: stmmac: xgmac: fix disabling flexible PPS output](https://lore.kernel.org/all/20261205092716.17734-1-jjc@jclark.com/)
  * [net: stmmac: xgmac: fix flexible PPS outputs 1-3 before core 3.20](https://lore.kernel.org/all/20261210111619.874604-1-jjc@jclark.com/)
* External PHC clock
  * [net: stmmac: dwmac-socfpga: fix FPGA PTP clock select on Arria 10 and later](https://lore.kernel.org/all/20261213131847.1084001-1-jjc@jclark.com/)
  * [fix(intel): allow TSN_GLOBAL access on Agilex 5](https://review.trustedfirmware.org/c/TF-A/trusted-firmware-a/+/57900) (TF-A)
