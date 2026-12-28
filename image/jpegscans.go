package image

import (
	"bytes"
	"io"
)

// The most scans of a JPEG. A sequential one stores each of its up to four components
// once. Encoders write about ten scans to a progressive one, and cjpeg accepts scripts
// of up to 100.
const (
	maxSequentialScans  = 4
	maxProgressiveScans = 100
)

// scanLimit reads a JPEG file and fails with Invalid at one scan too many. The decoder
// goes through the whole picture for each scan, which may take 20 bytes of the file, so
// that without a limit a small file keeps a CPU busy for minutes.
type scanLimit struct {
	r           io.Reader
	state       scanState
	skip        int // bytes left in the segment, or the first byte of its length
	progressive bool
	scans       int
}

type scanState int

const (
	inData   scanState = iota // up to the next 0xff
	inMarker                  // after 0xff
	inLength                  // at the first byte of the length of a segment
	inLength2
	inSegment
	atEnd // after the picture, where phones append others
)

func (l *scanLimit) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	for b := p[:n]; len(b) > 0; b = b[1:] {
		if l.state == inData {
			i := bytes.IndexByte(b, 0xff)
			if i < 0 {
				break
			}
			b = b[i:]
		}
		if !l.next(b[0]) {
			return 0, Invalid{}
		}
	}
	return n, err
}

// next follows the markers as the decoder does, and says whether to go on.
func (l *scanLimit) next(b byte) bool {
	switch l.state {
	case inData: // Read skips to 0xff
		l.state = inMarker
	case inMarker:
		switch {
		case b == 0xff: // padding
		case b == 0x00, b == 0xd8, b >= 0xd0 && b <= 0xd7: // an escaped 0xff, the start of the file, a restart
			l.state = inData
		case b == 0xd9:
			l.state = atEnd
		default:
			l.state = inLength
			l.progressive = l.progressive || b == 0xc2
			if b == 0xda {
				l.scans++
			}
		}
	case inLength:
		l.skip = int(b) << 8
		l.state = inLength2
	case inLength2:
		l.skip += int(b) - 2
		l.state = inSegment
		if l.skip <= 0 {
			l.state = inData
		}
	case inSegment:
		l.skip--
		if l.skip == 0 {
			l.state = inData
		}
	case atEnd:
	}
	if l.progressive {
		return l.scans <= maxProgressiveScans
	}
	return l.scans <= maxSequentialScans
}
