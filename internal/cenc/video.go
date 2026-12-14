package cenc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
)

// Video is the HEVC track of a file, for decoding it outside the player:
// what a web view without an HEVC decoder cannot do.
type Video struct {
	Params  [][]byte // the parameter sets every decoder starts with, as NAL units
	NALSize int      // the bytes of the length before each NAL unit in a sample
	Samples []VideoSample
}

// VideoSample is one coded picture, in decoding order.
type VideoSample struct {
	Off  int64
	Size int64
	Time float64 // when the picture shows, in seconds
	Sync bool    // decoding can start here
}

// At is the sample to start decoding from to show the picture at t seconds.
func (v *Video) At(t float64) int {
	at := 0
	for i, s := range v.Samples {
		if s.Sync && s.Time <= t {
			at = i
		}
	}
	return at
}

// Video reads the file's HEVC track.
func (l *Layout) Video() (*Video, error) {
	root, ok := parseBox(l.moov, 0, len(l.moov))
	if !ok {
		return nil, errors.New("cenc: not a moov box")
	}
	for _, b := range root.children() {
		if b.typ == "trak" && b.handler() == "vide" {
			return b.video()
		}
	}
	return nil, errors.New("cenc: no video track")
}

// WithoutVideo is the same file with its video track hidden, so that a
// player without a decoder for it plays the sound alone. As decryption, it
// moves no byte: the track's box is renamed.
func (l *Layout) WithoutVideo() *Layout {
	out := *l
	out.moov = append([]byte(nil), l.moov...)
	if root, ok := parseBox(out.moov, 0, len(out.moov)); ok {
		for _, b := range root.children() {
			if b.typ == "trak" && b.handler() == "vide" {
				b.rename("free")
			}
		}
	}
	return &out
}

// handler is what a trak holds: "vide" or "soun".
func (b box) handler() string {
	if h, ok := b.find("mdia", "hdlr"); ok && len(h.body) >= 12 {
		return string(h.body[8:12])
	}
	return ""
}

func (b box) video() (*Video, error) {
	mdhd, ok := b.find("mdia", "mdhd")
	if !ok || len(mdhd.body) < 24 {
		return nil, errors.New("cenc: no mdhd box")
	}
	scale := float64(binary.BigEndian.Uint32(mdhd.body[12:]))
	if mdhd.body[0] == 1 {
		scale = float64(binary.BigEndian.Uint32(mdhd.body[20:]))
	}
	if scale <= 0 {
		return nil, errors.New("cenc: bad time scale")
	}
	stbl, ok := b.find("mdia", "minf", "stbl")
	if !ok {
		return nil, errors.New("cenc: no sample table")
	}
	v := &Video{}
	if err := v.readConfig(stbl); err != nil {
		return nil, err
	}
	if err := v.readSamples(stbl, scale, b.editStart()); err != nil {
		return nil, err
	}
	return v, nil
}

// editStart is the media time, in the track's scale, its edit list starts
// at, which takes back the delay of pictures coded out of order.
func (b box) editStart() int64 {
	elst, ok := b.find("edts", "elst")
	if !ok || len(elst.body) < 8 {
		return 0
	}
	n, body := int(binary.BigEndian.Uint32(elst.body[4:])), elst.body[8:]
	size := 12
	if elst.body[0] == 1 {
		size = 20
	}
	for k := 0; k < n && size*k+size <= len(body); k++ {
		e := body[size*k:]
		var at int64
		if size == 12 {
			at = int64(int32(binary.BigEndian.Uint32(e[4:])))
		} else {
			at = int64(binary.BigEndian.Uint64(e[8:]))
		}
		if at >= 0 { // -1 is an empty edit
			return at
		}
	}
	return 0
}

// readConfig reads the decoder's parameters from the sample description.
func (v *Video) readConfig(stbl box) error {
	stsd, ok := stbl.find("stsd")
	if !ok || len(stsd.body) < 8 {
		return errors.New("cenc: no stsd box")
	}
	entry, ok := parseBox(stsd.buf, stsd.bodyAt+8, stsd.end)
	if !ok || entry.typ != "hvc1" && entry.typ != "hev1" {
		return fmt.Errorf("cenc: the video is %q, not HEVC", entry.typ)
	}
	for _, b := range entry.childrenFrom(78) {
		if b.typ != "hvcC" {
			continue
		}
		c := b.body
		if len(c) < 23 {
			return errors.New("cenc: bad hvcC")
		}
		v.NALSize = int(c[21]&3) + 1
		p := 23
		for range int(c[22]) {
			if p+3 > len(c) {
				return errors.New("cenc: bad hvcC")
			}
			n := int(binary.BigEndian.Uint16(c[p+1:]))
			p += 3
			for range n {
				if p+2 > len(c) {
					return errors.New("cenc: bad hvcC")
				}
				size := int(binary.BigEndian.Uint16(c[p:]))
				p += 2
				if p+size > len(c) {
					return errors.New("cenc: bad hvcC")
				}
				v.Params = append(v.Params, c[p:p+size])
				p += size
			}
		}
		return nil
	}
	return errors.New("cenc: no hvcC box")
}

// readSamples reads where the samples are and when they show.
func (v *Video) readSamples(stbl box, scale float64, start int64) error {
	var sizes, stsc []uint32
	var chunks []int64
	var times, shifts [][2]int64 // a count of samples, and their duration or shift
	var sync []uint32
	allSync := true
	for _, b := range stbl.children() {
		if len(b.body) < 8 {
			continue
		}
		n, e := int(binary.BigEndian.Uint32(b.body[4:])), b.body[8:]
		u32 := func(at int) uint32 { return binary.BigEndian.Uint32(e[at:]) }
		switch b.typ {
		case "stsz":
			fixed := uint32(n)
			if len(e) < 4 {
				return errors.New("cenc: bad stsz")
			}
			n = int(u32(0))
			if fixed == 0 && len(e) < 4+4*n || n > 1<<24 {
				return errors.New("cenc: bad stsz")
			}
			sizes = make([]uint32, n)
			for k := range sizes {
				if sizes[k] = fixed; fixed == 0 {
					sizes[k] = u32(4 + 4*k)
				}
			}
		case "stsc":
			for k := 0; k < n && 12*k+12 <= len(e); k++ {
				stsc = append(stsc, u32(12*k), u32(12*k+4))
			}
		case "stco":
			for k := 0; k < n && 4*k+4 <= len(e); k++ {
				chunks = append(chunks, int64(u32(4*k)))
			}
		case "co64":
			for k := 0; k < n && 8*k+8 <= len(e); k++ {
				chunks = append(chunks, int64(binary.BigEndian.Uint64(e[8*k:])))
			}
		case "stts":
			for k := 0; k < n && 8*k+8 <= len(e); k++ {
				times = append(times, [2]int64{int64(u32(8 * k)), int64(u32(8*k + 4))})
			}
		case "ctts":
			for k := 0; k < n && 8*k+8 <= len(e); k++ {
				// Signed in version 1, and by many writers in version 0.
				shifts = append(shifts, [2]int64{int64(u32(8 * k)), int64(int32(u32(8*k + 4)))})
			}
		case "stss":
			allSync = false
			for k := 0; k < n && 4*k+4 <= len(e); k++ {
				sync = append(sync, u32(4*k))
			}
		}
	}
	if len(sizes) == 0 || len(stsc) == 0 || len(chunks) == 0 || len(times) == 0 {
		return errors.New("cenc: the video track has no samples")
	}

	v.Samples = make([]VideoSample, 0, len(sizes))
	for e := 0; e < len(stsc); e += 2 {
		first, last := int(stsc[e])-1, len(chunks)
		if e+2 < len(stsc) {
			last = int(stsc[e+2]) - 1
		}
		for c := max(first, 0); c < last && c < len(chunks); c++ {
			off := chunks[c]
			for j := 0; j < int(stsc[e+1]) && len(v.Samples) < len(sizes); j++ {
				size := int64(sizes[len(v.Samples)])
				v.Samples = append(v.Samples, VideoSample{Off: off, Size: size, Sync: allSync})
				off += size
			}
		}
	}
	if len(v.Samples) != len(sizes) {
		return fmt.Errorf("cenc: chunks hold %d of %d samples", len(v.Samples), len(sizes))
	}
	for _, n := range sync {
		if n >= 1 && int(n) <= len(v.Samples) {
			v.Samples[n-1].Sync = true
		}
	}
	dts, t, s := int64(0), runs{list: times}, runs{list: shifts}
	for k := range v.Samples {
		v.Samples[k].Time = float64(dts+s.next()-start) / scale
		dts += t.next()
	}
	if !sort.SliceIsSorted(v.Samples, func(i, j int) bool { return v.Samples[i].Off < v.Samples[j].Off }) {
		return errors.New("cenc: the video's samples are out of order")
	}
	return nil
}

// runs reads a run-length list, a value for each sample.
type runs struct {
	list [][2]int64
	used int64
}

func (r *runs) next() int64 {
	for len(r.list) > 0 && r.used >= r.list[0][0] {
		r.list, r.used = r.list[1:], 0
	}
	if len(r.list) == 0 {
		return 0
	}
	r.used++
	return r.list[0][1]
}
