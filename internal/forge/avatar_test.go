package forge

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

// quarters is a w×h picture with a colour in each corner.
func quarters(w, h int) *image.NRGBA {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.NRGBA{A: 255}
			switch {
			case x < w/2 && y < h/2:
				c.R = 255
			case y < h/2:
				c.G = 255
			case x < w/2:
				c.B = 255
			}
			m.SetNRGBA(x, y, c)
		}
	}
	return m
}

func corners(t *testing.T, data []byte) string {
	t.Helper()
	m, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	n := m.Bounds().Dx()
	if m.Bounds().Dy() != n || n > avatarSize {
		t.Errorf("size: %v", m.Bounds())
	}
	var s strings.Builder
	for _, p := range [][2]int{{n / 4, n / 4}, {3 * n / 4, n / 4}, {n / 4, 3 * n / 4}, {3 * n / 4, 3 * n / 4}} {
		switch r, g, b, _ := m.At(p[0], p[1]).RGBA(); {
		case r > 0x8000:
			s.WriteByte('r')
		case g > 0x8000:
			s.WriteByte('g')
		case b > 0x8000:
			s.WriteByte('b')
		default:
			s.WriteByte('k')
		}
	}
	return s.String()
}

func withExif(jpg []byte, bo binary.AppendByteOrder, orientation uint16) []byte {
	head := "MM"
	if bo.String() == "LittleEndian" {
		head = "II"
	}
	tiff := bo.AppendUint32(bo.AppendUint16([]byte(head), 42), 8)
	tiff = bo.AppendUint16(tiff, 1)
	tiff = bo.AppendUint16(bo.AppendUint32(bo.AppendUint16(bo.AppendUint16(tiff, 0x0112), 3), 1), orientation)
	tiff = append(tiff, "\x00\x00GPS 48.2082 16.3738"...)
	seg := append([]byte("Exif\x00\x00"), tiff...)
	out := append([]byte{0xff, 0xd8, 0xff, 0xe1}, binary.BigEndian.AppendUint16(nil, uint16(len(seg)+2))...)
	return append(append(out, seg...), jpg[2:]...)
}

func TestMakeAvatar(t *testing.T) {
	t.Parallel()

	var j, p, g bytes.Buffer
	if err := jpeg.Encode(&j, quarters(600, 600), nil); err != nil {
		t.Fatal(err)
	}
	png.Encode(&p, quarters(900, 500))
	gif.Encode(&g, quarters(40, 40), nil)
	for name, b := range map[string][]byte{"jpeg": j.Bytes(), "png": p.Bytes(), "gif": g.Bytes()} {
		typ, data, err := makeAvatar(b)
		if err != nil || typ != "image/jpeg" || corners(t, data) != "rgbk" {
			t.Errorf("%s: %s %v", name, typ, err)
		}
	}

	// photos are turned upright, and lose where they were taken
	for o, want := range map[uint16]string{1: "rgbk", 2: "grkb", 3: "kbgr", 4: "bkrg", 5: "rbgk", 6: "brkg", 7: "kgbr", 8: "gkrb", 9: "rgbk"} {
		for _, bo := range []binary.AppendByteOrder{binary.BigEndian, binary.LittleEndian} {
			_, data, err := makeAvatar(withExif(j.Bytes(), bo, o))
			if err != nil {
				t.Fatal(err)
			}
			if got := corners(t, data); got != want {
				t.Errorf("orientation %d %s: %s, want %s", o, bo, got, want)
			}
			if bytes.Contains(data, []byte("GPS")) || bytes.Contains(data, []byte("Exif")) {
				t.Error("the metadata is still there")
			}
		}
	}

	// transparency survives
	m := quarters(300, 300)
	m.SetNRGBA(0, 0, color.NRGBA{})
	var tr bytes.Buffer
	png.Encode(&tr, m)
	if typ, _, err := makeAvatar(tr.Bytes()); err != nil || typ != "image/png" {
		t.Errorf("transparent: %s %v", typ, err)
	}

	// a tiny file that claims to be huge isn't unpacked
	bomb := bytes.Clone(p.Bytes())
	binary.BigEndian.PutUint32(bomb[16:], 60000)
	binary.BigEndian.PutUint32(bomb[20:], 60000)
	for name, b := range map[string][]byte{"empty": nil, "text": []byte("hello"), "cut off": p.Bytes()[:200], "too large": make([]byte, MaxAvatarUpload+1),
		"bomb": bomb, "svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), "html": []byte("GIF89a<script>")} {
		if _, _, err := makeAvatar(b); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func FuzzExifOrientation(f *testing.F) {
	var j bytes.Buffer
	jpeg.Encode(&j, quarters(8, 8), nil)
	f.Add(withExif(j.Bytes(), binary.LittleEndian, 6))
	f.Add([]byte{0xff, 0xd8, 0xff, 0xe1, 0, 8, 'E', 'x', 'i', 'f', 0, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		if o := exifOrientation(b); o < 1 || o > 8 {
			t.Errorf("orientation %d", o)
		}
	})
}
