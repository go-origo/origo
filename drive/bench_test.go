package drive_test

import (
	"context"
	"testing"

	"github.com/go-origo/origo/drive"
)

// A move on the app's own disks, and a copy in memory, must cost the same for a
// file of any size.
func BenchmarkRelocate(b *testing.B) {
	const size = 50_000_000
	swap := func(ctx context.Context, i int) error {
		if i%2 == 0 {
			return drive.Move(ctx, "a", "b")
		}
		return drive.Move(ctx, "b", "a")
	}
	for _, bm := range []struct {
		name, driver string
		op           func(ctx context.Context, i int) error
	}{
		{"LocalMove50MB", drive.Local, swap},
		{"MemMove50MB", drive.Memory, swap},
		{"MemCopy50MB", drive.Memory, func(ctx context.Context, _ int) error { return drive.Copy(ctx, "a", "b") }},
	} {
		b.Run(bm.name, func(b *testing.B) {
			inApp(b, drive.Config{Driver: bm.driver, Root: b.TempDir()}, func(ctx context.Context) {
				if err := drive.Put(ctx, "a", make([]byte, size)); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				for i := 0; b.Loop(); i++ {
					if err := bm.op(ctx, i); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
