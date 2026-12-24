package main

import "slices"

// window is a sliding time window made of fixed-width buckets. It keeps a
// running sum so reading the total is O(1) and costs no allocation.
type window struct {
	buckets []uint64
	width   int64 // seconds per bucket
	head    int64 // absolute bucket index of the newest bucket
	sum     uint64
}

func newWindow(buckets int, widthSeconds int64) window {
	return window{buckets: make([]uint64, buckets), width: widthSeconds}
}

func (w *window) advance(nowUnix int64) {
	idx := nowUnix / w.width
	if idx <= w.head {
		return
	}
	n := int64(len(w.buckets))
	if idx-w.head >= n {
		clear(w.buckets)
		w.sum = 0
	} else {
		for i := w.head + 1; i <= idx; i++ {
			slot := i % n
			w.sum -= w.buckets[slot]
			w.buckets[slot] = 0
		}
	}
	w.head = idx
}

func (w *window) add(nowUnix int64, bytes uint64) {
	w.advance(nowUnix)
	w.buckets[w.head%int64(len(w.buckets))] += bytes
	w.sum += bytes
}

// raise turns the newest bucket into a high-water mark; read such a window
// with peak, not total.
func (w *window) raise(nowUnix int64, value uint64) {
	w.advance(nowUnix)
	slot := w.head % int64(len(w.buckets))
	if value > w.buckets[slot] {
		w.sum += value - w.buckets[slot]
		w.buckets[slot] = value
	}
}

func (w *window) peak(nowUnix int64) uint64 {
	if len(w.buckets) == 0 {
		return 0
	}
	w.advance(nowUnix)
	return slices.Max(w.buckets)
}

func (w *window) total(nowUnix int64) uint64 {
	w.advance(nowUnix)
	return w.sum
}

// bucketAt returns the bucket holding atUnix, if it is still inside the window.
func (w *window) bucketAt(nowUnix, atUnix int64) (uint64, bool) {
	w.advance(nowUnix)
	n := int64(len(w.buckets))
	idx := atUnix / w.width
	if idx > w.head || idx <= w.head-n {
		return 0, false
	}
	return w.buckets[idx%n], true
}

// totalSince counts writes after sinceUnix: later buckets in full, plus what
// the since-bucket gained beyond base (its value at sinceUnix).
func (w *window) totalSince(nowUnix, sinceUnix int64, base uint64) uint64 {
	total := w.totalAfter(nowUnix, sinceUnix)
	if v, ok := w.bucketAt(nowUnix, sinceUnix); ok && v > base {
		total += v - base
	}
	return total
}

// totalAfter sums only buckets that start after the one containing sinceUnix.
func (w *window) totalAfter(nowUnix, sinceUnix int64) uint64 {
	w.advance(nowUnix)
	n := int64(len(w.buckets))
	since := sinceUnix / w.width
	if since < w.head-n+1 {
		return w.sum
	}
	var total uint64
	for i := since + 1; i <= w.head; i++ {
		total += w.buckets[i%n]
	}
	return total
}
