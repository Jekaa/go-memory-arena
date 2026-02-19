package arena_test

import (
	"memory-arena/arena"
	"runtime"
	"sync"
	"testing"
	"unsafe"
)

func TestAllocate_BasicCorrectness(t *testing.T) {
	a := arena.NewArena(1024 * 1024)
	defer a.Free()

	buf, err := a.Allocate(64)
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if len(buf) != 64 {
		t.Errorf("expected len=64, got %d", len(buf))
	}

	// Проверяем, что память обнулена.
	for i, b := range buf {
		if b != 0 {
			t.Errorf("byte[%d] = %d, want 0", i, b)
		}
	}
}

func TestAlignment(t *testing.T) {
	a := arena.NewArena(1024 * 1024)
	defer a.Free()

	for _, align := range []int{1, 2, 4, 8, 16, 32, 64} {
		buf, err := a.AllocateAligned(1, align)
		if err != nil {
			t.Fatalf("AllocateAligned(%d): %v", align, err)
		}
		addr := uintptr(unsafe.Pointer(&buf[0]))
		if addr%uintptr(align) != 0 {
			t.Errorf("align=%d: address %x is not aligned", align, addr)
		}
	}
}

func TestReset_ReusesMemory(t *testing.T) {
	a := arena.NewArena(1024 * 1024)
	defer a.Free()

	statsBefore := a.Stats()
	a.Allocate(1024)
	a.Reset()
	statsAfter := a.Stats()

	// После Reset количество блоков не должно расти.
	a.Allocate(1024)
	if a.Stats().BlockCount > statsAfter.BlockCount {
		t.Error("Reset should reuse blocks, not allocate new ones")
	}
	_ = statsBefore
}

func TestNew_TypedAllocation(t *testing.T) {
	type Point struct {
		X, Y float64
	}

	a := arena.NewArena(1024 * 1024)
	defer a.Free()

	p, err := arena.New[Point](a)
	if err != nil {
		t.Fatalf("New[Point]: %v", err)
	}
	p.X = 3.14
	p.Y = 2.71

	if p.X != 3.14 || p.Y != 2.71 {
		t.Errorf("unexpected values: %+v", p)
	}
}

func TestConcurrentAllocations(t *testing.T) {
	a := arena.NewArena(64 * 1024 * 1024)
	defer a.Free()

	const goroutines = 100
	const allocsPerG = 1000

	var wg sync.WaitGroup
	wg.Add(goroutines)

	for range goroutines {
		go func() {
			defer wg.Done()
			for range allocsPerG {
				buf, err := a.Allocate(64)
				if err != nil {
					t.Errorf("concurrent Allocate: %v", err)
					return
				}
				// Пишем в буфер, чтобы детектор гонок мог поймать проблемы.
				buf[0] = 1
				buf[63] = 2
			}
		}()
	}

	wg.Wait()
}

// BenchmarkArenaVsHeap сравнивает скорость аллокации.
func BenchmarkArena(b *testing.B) {
	a := arena.NewArena(64 * 1024 * 1024)
	defer a.Free()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%10000 == 0 {
			a.Reset()
		}
		a.Allocate(64)
	}
}

func BenchmarkHeap(b *testing.B) {
	for i := 0; i < b.N; i++ {
		buf := make([]byte, 64)
		_ = buf
	}
	runtime.GC()
}
