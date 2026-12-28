package image

import (
	"bytes"
	"encoding/binary"
)

// jpegOrientation returns the EXIF orientation, 1 to 8, in the segments at the start of
// a JPEG file, and 1 when there is none or it makes no sense. file may be cut anywhere.
func jpegOrientation(file []byte) int {
	for i := 2; i+4 <= len(file) && file[i] == 0xff; {
		marker := file[i+1]
		if marker == 0xff { // padding
			i++
			continue
		}
		end := i + 2 + int(binary.BigEndian.Uint16(file[i+2:]))
		if marker == 0xda || end < i+4 || end > len(file) { // the picture starts, or a bad length
			return 1
		}
		if exif, ok := bytes.CutPrefix(file[i+4:end], []byte("Exif\x00\x00")); ok && marker == 0xe1 {
			return exifOrientation(exif)
		}
		i = end
	}
	return 1
}

// exifOrientation reads the orientation tag from the first directory of EXIF data,
// which has the structure of a TIFF file.
func exifOrientation(b []byte) int {
	if len(b) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(b[:4]) {
	case "II*\x00":
		order = binary.LittleEndian
	case "MM\x00*":
		order = binary.BigEndian
	default:
		return 1
	}
	offset := order.Uint32(b[4:])
	if uint64(offset)+2 > uint64(len(b)) {
		return 1
	}
	b = b[offset:]
	entries := b[2:]
	for range order.Uint16(b) {
		if len(entries) < 12 {
			return 1
		}
		const orientation, short = 0x0112, 3
		if order.Uint16(entries) == orientation {
			value := int(order.Uint16(entries[8:]))
			if order.Uint16(entries[2:]) != short || value < 1 || value > 8 {
				return 1
			}
			return value
		}
		entries = entries[12:]
	}
	return 1
}
