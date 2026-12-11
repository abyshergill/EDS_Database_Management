package store

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"math"
	"math/rand/v2"
)

// SeedUser is an account created on first start so someone can log in.
type SeedUser struct {
	Username, Password, FirstName, LastName string
	Admin                                   bool
}

// SeedUsers are created when the database has no accounts. They must change
// their password at first login. Keep README.md in sync with this list.
var SeedUsers = []SeedUser{
	{Username: "admin", Password: "EdsAdmin#2026", FirstName: "System", LastName: "Administrator", Admin: true},
	{Username: "analyst", Password: "EdsUser#2026", FirstName: "Lab", LastName: "Analyst"},
}

type seedRecord struct {
	component, vhxRemark, edsRemark, remark string
	elements                                []float64 // relative peak heights for the EDS chart
	by                                      int       // index into SeedUsers
}

var seedRecords = []seedRecord{
	{"Connector housing A12", "Discoloration near pin 3, 200x.", "Cu, Zn dominant; trace S suggests sulfide tarnish.",
		"Sample from returned unit RMA-1042.", []float64{0.2, 0.9, 0.7, 0.15, 0.1}, 0},
	{"PCB solder joint J7", "Cracked fillet visible at 500x.", "Sn/Ag/Cu as expected; no Pb detected.",
		"Thermal-cycling failure candidate.", []float64{0.95, 0.3, 0.25, 0.05, 0.02}, 1},
	{"Heat sink fin", "White residue on fin edge.", "Al with Cl and Na peaks: likely salt contamination.",
		"", []float64{0.85, 0.1, 0.35, 0.3, 0.05}, 1},
}

// Seed creates the seed accounts (and a few sample records) if the database
// has no users yet. It is a no-op on an existing database.
func (s *Store) Seed(ctx context.Context, media *Media) error {
	n, err := s.CountUsers(ctx)
	if err != nil || n > 0 {
		return err
	}
	users := make([]*User, len(SeedUsers))
	for i, su := range SeedUsers {
		u := &User{Username: su.Username, FirstName: su.FirstName, LastName: su.LastName,
			IsAdmin: su.Admin, IsActive: true, MustChangePassword: true}
		if err := s.CreateUser(ctx, u, su.Password); err != nil {
			return err
		}
		users[i] = u
		slog.Info("seeded account", "username", u.Username, "admin", u.IsAdmin)
	}

	var existing int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM records`).Scan(&existing); err != nil || existing > 0 {
		return err
	}
	for i, sr := range seedRecords {
		r := &Record{Component: sr.component, VHXRemark: sr.vhxRemark, EDSRemark: sr.edsRemark, Remark: sr.remark}
		if media != nil {
			if b, err := encodePNG(micrograph(int64(i))); err == nil {
				r.VHXImage, _ = media.Save("vhx", ".png", b)
			}
			if b, err := encodePNG(spectrum(sr.elements)); err == nil {
				r.EDSImage, _ = media.Save("eds", ".png", b)
			}
		}
		if err := s.CreateRecord(ctx, r, users[sr.by]); err != nil {
			return err
		}
	}
	slog.Info("seeded sample records", "count", len(seedRecords))
	return nil
}

func encodePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	err := png.Encode(&buf, img)
	return buf.Bytes(), err
}

// micrograph draws a grainy grey surface with a few dark spots.
func micrograph(seed int64) image.Image {
	const w, h = 320, 240
	rng := rand.New(rand.NewPCG(uint64(seed), 42))
	img := image.NewGray(image.Rect(0, 0, w, h))
	type spot struct{ x, y, r float64 }
	spots := make([]spot, 4)
	for i := range spots {
		spots[i] = spot{rng.Float64() * w, rng.Float64() * h, 12 + rng.Float64()*30}
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := 150 + 40*math.Sin(float64(x)/23+float64(seed)) + 25*math.Cos(float64(y)/17) + rng.Float64()*30
			for _, sp := range spots {
				if d := math.Hypot(float64(x)-sp.x, float64(y)-sp.y); d < sp.r {
					v -= 90 * (1 - d/sp.r)
				}
			}
			img.SetGray(x, y, color.Gray{uint8(max(0, min(255, v)))})
		}
	}
	return img
}

// spectrum draws a simple EDS-style spectrum with peaks at fixed energies.
func spectrum(peaks []float64) image.Image {
	const w, h = 320, 240
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bg, axis, fill := color.RGBA{255, 255, 255, 255}, color.RGBA{156, 163, 175, 255}, color.RGBA{79, 70, 229, 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, bg)
		}
	}
	centres := []float64{0.15, 0.3, 0.48, 0.65, 0.82}
	base := h - 20
	for x := 10; x < w-10; x++ {
		t := float64(x-10) / float64(w-20)
		v := 0.05 * math.Exp(-t*3) // bremsstrahlung background
		for i, c := range centres {
			if i < len(peaks) {
				v += peaks[i] * math.Exp(-math.Pow((t-c)/0.012, 2))
			}
		}
		top := base - int(v*float64(base-15))
		for y := top; y < base; y++ {
			img.Set(x, y, fill)
		}
	}
	for x := 10; x < w-10; x++ {
		img.Set(x, base, axis)
	}
	for y := 10; y <= base; y++ {
		img.Set(10, y, axis)
	}
	return img
}
