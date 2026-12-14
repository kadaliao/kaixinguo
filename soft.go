package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"runtime"
	"strconv"
	"time"

	"github.com/gen2brain/h265/hevc"

	"github.com/kadaliao/kaixinguo/internal/cenc"
)

// Every episode is HEVC, which some web views cannot decode: WebView2 needs
// the HEVC Video Extensions, WebKitGTK a GStreamer plugin. For those the
// app decodes the picture itself. The page's video then plays the same
// file with the video track hidden, which keeps its clock, its sound and
// its controls, and the page draws the pictures it asks for over it.

// softHeight is the tallest picture, by its shorter side, that the app
// decodes itself: every size is offered, and this one leaves room for
// double speed on a modest processor.
const softHeight = 720

const (
	softBatch = 8               // pictures in an answer, at most
	softAhead = 8               // decoded pictures waiting to be asked for
	softIdle  = 2 * time.Minute // how long a session waits for the page
	softTries = 4               // reads of the CDN that may fail in a row
)

// softSession decodes one episode from one place on. The page asks for its
// pictures a few at a time, so a page that stops asking stops the decoding
// rather than filling its memory.
type softSession struct {
	id     int64 // the page counts them up
	cancel context.CancelFunc
	frames chan softFrame // closed at the end, or on an error
	err    error          // why frames closed early; read after it closed
	idle   *time.Timer
}

// softFrame is a picture as the page takes it: a header, then its planes.
type softFrame []byte

// softHeader is the size of a frame's header: its time in milliseconds
// (float64), its width, height, and whether its colors are BT.709 and of
// full range (uint16 each), and four bytes of nothing, which keep the
// planes after it aligned.
const softHeader = 20

// serveFrames answers with the next pictures of session id, which starts at
// t seconds when it is new. X-End tells that none follow.
func (p *proxy) serveFrames(w http.ResponseWriter, r *http.Request, s *stream) {
	q := r.URL.Query()
	start, _ := strconv.ParseFloat(q.Get("t"), 64)
	id, _ := strconv.ParseInt(q.Get("id"), 10, 64)
	ss, err := p.softSession(r.Context(), s, id, start)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	ss.idle.Reset(softIdle)
	var out []softFrame
	size := 0
	take := func(f softFrame, ok bool) bool {
		if ok {
			out = append(out, f)
			size += len(f)
		}
		return ok
	}
	more := true
	// Wait for one; take what else is there.
	select {
	case f, ok := <-ss.frames:
		more = take(f, ok)
	case <-r.Context().Done():
		return
	}
	for more && len(out) < softBatch {
		select {
		case f, ok := <-ss.frames:
			more = take(f, ok)
			continue
		default:
		}
		break
	}
	if !more && ss.err != nil && len(out) == 0 {
		http.Error(w, ss.err.Error(), http.StatusBadGateway)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(size))
	if !more && ss.err == nil {
		h.Set("X-End", "1")
	}
	w.WriteHeader(http.StatusOK)
	for _, f := range out {
		if _, err := w.Write(f); err != nil {
			return
		}
	}
}

// softSession returns session id, started at start seconds of s when the
// page asks for it the first time. The app plays one episode at a time, so
// a new session ends the one before it, whose late requests start nothing.
func (p *proxy) softSession(ctx context.Context, s *stream, id int64, start float64) (*softSession, error) {
	if id <= 0 || math.IsNaN(start) {
		return nil, errors.New("no session")
	}
	p.mu.Lock()
	ss := p.soft
	p.mu.Unlock()
	if ss != nil && ss.id == id {
		return ss, nil
	}
	if err := p.prepareSoft(ctx, s); err != nil {
		return nil, err
	}
	run, cancel := context.WithCancel(context.Background())
	ss = &softSession{id: id, cancel: cancel, frames: make(chan softFrame, softAhead)}
	ss.idle = time.AfterFunc(softIdle, cancel)
	p.mu.Lock()
	if cur := p.soft; cur != nil && cur.id >= id { // another request won
		p.mu.Unlock()
		ss.idle.Stop()
		cancel()
		if cur.id > id {
			return nil, errors.New("the session is over")
		}
		return cur, nil
	} else if cur != nil {
		cur.cancel()
	}
	p.soft = ss
	p.mu.Unlock()
	go func() {
		defer ss.idle.Stop()
		defer cancel()
		ss.err = p.decode(run, s, max(0, start), ss.frames)
		close(ss.frames)
	}()
	return ss, nil
}

// prepareSoft learns the file's layout, clear files' too, and its pictures.
func (p *proxy) prepareSoft(ctx context.Context, s *stream) error {
	if err := p.prepare(ctx, s); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.video != nil {
		return nil
	}
	l := s.layout
	if l == nil {
		var err error
		l, err = cenc.Open(func(off, n int64) ([]byte, error) {
			b, _, err := p.fetch(ctx, s.urls[s.good], off, off+n-1)
			return b, err
		}, s.size, nil)
		if err != nil {
			return err
		}
	}
	v, err := l.Video()
	if err != nil {
		return err
	}
	s.video, s.sound = v, l.WithoutVideo()
	return nil
}

// decode sends the pictures of s from start seconds on to out, until the
// end or until ctx ends.
func (p *proxy) decode(ctx context.Context, s *stream, start float64, out chan<- softFrame) error {
	v := s.video
	var d hevc.Decoder
	threads := max(1, min(runtime.NumCPU(), 8))
	d.Threads(threads)
	d.FrameThreads(min(threads, 4))
	d.FrameSizeLimit(4096 * 4096)
	for _, ps := range v.Params {
		if nal, ok := hevc.ParseNAL(ps); ok {
			if _, err := d.DecodeNAL(nal); err != nil {
				return fmt.Errorf("decode: %w", err)
			}
		}
	}
	send := func(pics []*hevc.Picture) error {
		for _, pic := range pics {
			i := int(pic.Tag)
			// The pictures between the one decoding starts at and start are
			// only there for the ones after them, but for the last, which
			// is the one to show.
			shown := i >= len(v.Samples)-1 || v.Samples[i].Time >= start-0.05
			if !shown {
				pic.Release()
				continue
			}
			f, err := packFrame(pic, v.Samples[i].Time)
			pic.Release()
			if err != nil {
				return err
			}
			select {
			case out <- f:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	in := &softReader{p: p, s: s, ctx: ctx}
	defer in.close()
	bad := 0 // units that failed in a row
	for i := v.At(start); i < len(v.Samples); i++ {
		data, err := in.sample(v.Samples[i])
		if err != nil {
			return err
		}
		for _, nal := range hevc.SplitHVCC(data, v.NALSize) {
			nal.Tag = uint64(i)
			pics, err := d.DecodeNAL(nal)
			if serr := send(pics); serr != nil {
				return serr
			}
			// A damaged picture passes, as in any player; a stream the
			// decoder cannot read at all does not.
			if err == nil {
				bad = 0
			} else if bad++; bad > 60 {
				return fmt.Errorf("decode: %w", err)
			}
		}
	}
	return send(d.Flush())
}

// packFrame lays a picture out for the page: 8-bit 4:2:0, without padding.
func packFrame(pic *hevc.Picture, at float64) (softFrame, error) {
	w, h := pic.CropW&^1, pic.CropH&^1
	if pic.ChromaFormat != 1 || w <= 0 || h <= 0 || w > 1<<14 || h > 1<<14 {
		return nil, errors.New("decode: unsupported picture format")
	}
	f := make(softFrame, softHeader+w*h*3/2)
	binary.LittleEndian.PutUint64(f, math.Float64bits(at*1000))
	binary.LittleEndian.PutUint16(f[8:], uint16(w))
	binary.LittleEndian.PutUint16(f[10:], uint16(h))
	// What names no matrix is BT.709 from 720 lines up, as players take it.
	if pic.ColorMatrix == 1 || pic.ColorMatrix == 2 && min(w, h) >= 720 {
		binary.LittleEndian.PutUint16(f[12:], 1)
	}
	if pic.FullRange {
		binary.LittleEndian.PutUint16(f[14:], 1)
	}
	dst := f[softHeader:]
	plane := func(src []byte, src16 []uint16, stride, depth, x, y, w, h int) {
		for row := range h {
			at := (y+row)*stride + x
			if src16 != nil {
				for i, s := range src16[at : at+w] {
					dst[i] = byte(s >> (depth - 8))
				}
			} else {
				copy(dst, src[at:at+w])
			}
			dst = dst[w:]
		}
	}
	plane(pic.Y, pic.Y16, pic.StrideY, pic.BitDepth, pic.CropX, pic.CropY, w, h)
	plane(pic.Cb, pic.Cb16, pic.StrideC, pic.BitDepthC, pic.CropX/2, pic.CropY/2, w/2, h/2)
	plane(pic.Cr, pic.Cr16, pic.StrideC, pic.BitDepthC, pic.CropX/2, pic.CropY/2, w/2, h/2)
	return f, nil
}

// softReader reads samples in the order the file holds them, from one
// request that it makes again where it was when the CDN lets go of it, as
// it does when the viewer pauses for long.
type softReader struct {
	p    *proxy
	s    *stream
	ctx  context.Context
	body io.ReadCloser
	buf  *bufio.Reader
	pos  int64
}

func (r *softReader) close() {
	if r.body != nil {
		r.body.Close()
		r.body = nil
	}
}

func (r *softReader) sample(v cenc.VideoSample) ([]byte, error) {
	if v.Size < 0 || v.Off < 0 || v.Off+v.Size > r.s.size {
		return nil, errors.New("a sample is outside the file")
	}
	data := make([]byte, v.Size)
	var err error
	for try := range softTries {
		if try > 0 {
			r.close()
			select {
			case <-time.After(time.Duration(try) * 500 * time.Millisecond):
			case <-r.ctx.Done():
				return nil, r.ctx.Err()
			}
		}
		if err = r.read(data, v.Off); err == nil {
			if r.s.layout != nil {
				r.s.layout.Decrypt(data, v.Off)
			}
			return data, nil
		}
		if r.ctx.Err() != nil {
			return nil, r.ctx.Err()
		}
	}
	return nil, err
}

func (r *softReader) read(data []byte, off int64) error {
	if r.body == nil {
		body, err := r.p.open(r.ctx, r.s, off, r.s.size-1)
		if err != nil {
			return err
		}
		r.body, r.buf, r.pos = body, bufio.NewReaderSize(body, 256<<10), off
	}
	if off > r.pos { // the sound between the pictures
		if _, err := io.CopyN(io.Discard, r.buf, off-r.pos); err != nil {
			return err
		}
		r.pos = off
	}
	n, err := io.ReadFull(r.buf, data)
	r.pos += int64(n)
	return err
}
