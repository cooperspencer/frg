package forge

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"sync"

	"github.com/cooperspencer/frg/internal/store"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	// MaxAvatarUpload is the largest picture file accepted.
	MaxAvatarUpload = 10 << 20
	avatarSize      = 256
	// maxAvatarPixels bounds the memory a picture takes when it is unpacked:
	// a small file can claim to be huge.
	maxAvatarPixels = 25_000_000
)

// avatarMu: one picture is unpacked at a time, for the same reason.
var avatarMu sync.Mutex

// SetAvatar sets the profile picture of the actor, or of an organization they
// own. Site admins may change any.
func (f *Forge) SetAvatar(ctx context.Context, actor, owner *store.User, file []byte) error {
	if !f.CanManageOwnerSecrets(ctx, actor, owner) {
		return ErrForbidden
	}
	typ, data, err := makeAvatar(file)
	if err != nil {
		return err
	}
	return f.Store.SetAvatar(ctx, owner.ID, typ, data)
}

// DeleteAvatar goes back to the coloured letter.
func (f *Forge) DeleteAvatar(ctx context.Context, actor, owner *store.User) error {
	if !f.CanManageOwnerSecrets(ctx, actor, owner) {
		return ErrForbidden
	}
	return f.Store.DeleteAvatar(ctx, owner.ID)
}

// makeAvatar turns an uploaded file into a small square picture, cut from its
// middle. Nothing of the file itself is kept: what is served is always an
// image, without the place and camera that photos carry.
func makeAvatar(file []byte) (typ string, data []byte, err error) {
	if len(file) == 0 {
		return "", nil, errors.New("choose a picture first")
	}
	if len(file) > MaxAvatarUpload {
		return "", nil, fmt.Errorf("the picture is larger than %d MB", MaxAvatarUpload>>20)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(file))
	if err != nil {
		return "", nil, errors.New("this is not a picture the server can read: use JPEG, PNG, GIF or WebP")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxAvatarPixels {
		return "", nil, fmt.Errorf("the picture has %d × %d pixels, more than the %d million allowed: make it smaller first", cfg.Width, cfg.Height, maxAvatarPixels/1_000_000)
	}
	avatarMu.Lock()
	defer avatarMu.Unlock()
	src, _, err := image.Decode(bytes.NewReader(file))
	if err != nil {
		return "", nil, errors.New("the picture is damaged")
	}
	b := src.Bounds()
	side := min(b.Dx(), b.Dy())
	if side <= 0 {
		return "", nil, errors.New("the picture is empty")
	}
	x, y := b.Min.X+(b.Dx()-side)/2, b.Min.Y+(b.Dy()-side)/2
	n := min(side, avatarSize)
	small := image.NewNRGBA(image.Rect(0, 0, n, n))
	draw.CatmullRom.Scale(small, small.Bounds(), src, image.Rect(x, y, x+side, y+side), draw.Src, nil)
	if format == "jpeg" {
		small = upright(small, exifOrientation(file))
	}
	var out bytes.Buffer
	if small.Opaque() {
		typ, err = "image/jpeg", jpeg.Encode(&out, small, &jpeg.Options{Quality: 88})
	} else {
		typ, err = "image/png", png.Encode(&out, small)
	}
	return typ, out.Bytes(), err
}

// upright turns a square picture the way its EXIF orientation says.
func upright(m *image.NRGBA, orientation int) *image.NRGBA {
	n := m.Bounds().Dx()
	var from func(x, y int) color.NRGBA
	switch e := n - 1; orientation {
	case 2:
		from = func(x, y int) color.NRGBA { return m.NRGBAAt(e-x, y) }
	case 3:
		from = func(x, y int) color.NRGBA { return m.NRGBAAt(e-x, e-y) }
	case 4:
		from = func(x, y int) color.NRGBA { return m.NRGBAAt(x, e-y) }
	case 5:
		from = func(x, y int) color.NRGBA { return m.NRGBAAt(y, x) }
	case 6:
		from = func(x, y int) color.NRGBA { return m.NRGBAAt(y, e-x) }
	case 7:
		from = func(x, y int) color.NRGBA { return m.NRGBAAt(e-y, e-x) }
	case 8:
		from = func(x, y int) color.NRGBA { return m.NRGBAAt(e-y, x) }
	default:
		return m
	}
	out := image.NewNRGBA(m.Bounds())
	for y := range n {
		for x := range n {
			out.SetNRGBA(x, y, from(x, y))
		}
	}
	return out
}

// exifOrientation reads how a JPEG has to be turned: 1 (as it is) to 8.
// Phones store photos as the sensor saw them and note the rotation here.
func exifOrientation(b []byte) int {
	for i := 2; i+4 <= len(b) && b[i] == 0xff; {
		marker, size := b[i+1], int(binary.BigEndian.Uint16(b[i+2:]))
		if marker == 0xda || size < 2 || i+2+size > len(b) { // the picture itself starts
			return 1
		}
		seg := b[i+4 : i+2+size]
		i += 2 + size
		tiff, ok := bytes.CutPrefix(seg, []byte("Exif\x00\x00"))
		if marker != 0xe1 || !ok || len(tiff) < 8 {
			continue
		}
		var bo binary.ByteOrder = binary.BigEndian
		if tiff[0] == 'I' {
			bo = binary.LittleEndian
		}
		at := int64(bo.Uint32(tiff[4:]))
		if at+2 > int64(len(tiff)) {
			return 1
		}
		dir := tiff[at+2:]
		for n := int(bo.Uint16(tiff[at:])); n > 0 && len(dir) >= 12; n, dir = n-1, dir[12:] {
			if bo.Uint16(dir) == 0x0112 {
				if o := int(bo.Uint16(dir[8:])); o >= 1 && o <= 8 {
					return o
				}
				return 1
			}
		}
		return 1
	}
	return 1
}
