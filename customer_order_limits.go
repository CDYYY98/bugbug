package main

// customerOrderQuantityMax is the hard ceiling for a single customer pickup /
// shelf / auto-replenish order. Sized for one Team car (often 600-800, up to ~3000).
const customerOrderQuantityMax = 3000

// customerWatermarkMax is the max Hub target watermark for auto-replenish.
const customerWatermarkMax = 3000
