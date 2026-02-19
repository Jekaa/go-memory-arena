// Package arena реализует region-based аллокатор памяти.
//
// Основная идея: вместо того чтобы выделять каждый объект через runtime,
// мы берём большой кусок памяти (блок) и "отрезаем" от него куски с помощью
// bump pointer. GC видит только несколько блоков вместо тысяч объектов.
//
// ⚠️  Внимание: объекты в арене НЕ имеют деструкторов и НЕ управляются GC.
// Время жизни объекта == время жизни арены. Reset() инвалидирует ВСЕ указатели.
package arena

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

// ────────────────────────────────────────────────────────────────────────────
// Константы и вспомогательные функции
// ────────────────────────────────────────────────────────────────────────────

const (
	// defaultAlignment — минимальное выравнивание для x86-64 и ARM64.
	// Большинство типов (int64, float64, указатели) требуют 8-байтового выравнивания.
	// На некоторых архитектурах невыровненный доступ вызывает SIGBUS.
	defaultAlignment = 8

	// mmapThreshold — если блок >= этого размера, используем mmap вместо heap.
	// mmap не создаёт давления на GC, так как память не проходит через runtime.
	mmapThreshold = 32 * 1024 * 1024 // 32 MB
)

// alignUp округляет size до ближайшего кратного align.
// Используем битовую маску вместо деления — это быстрее.
// Требование: align должен быть степенью двойки.
func alignUp(size, align int) int {
	return (size + align - 1) &^ (align - 1)
}

// ────────────────────────────────────────────────────────────────────────────
// block — один непрерывный регион памяти
// ────────────────────────────────────────────────────────────────────────────

// block хранит непрерывный регион памяти и текущую позицию аллокации (bump pointer).
type block struct {
	data   []byte
	offset int
	mmaped bool // нужно ли вызывать munmap вместо GC
}

// newBlock выделяет блок памяти. Для больших блоков использует mmap,
// что позволяет избежать GC-давления и получить выровненную память от ОС.
func newBlock(size int) (*block, error) {
	b := &block{}

	if size >= mmapThreshold {
		// mmap MAP_ANONYMOUS: память не связана с файлом, обнулена ОС.
		// MAP_PRIVATE: изменения не видны другим процессам.
		data, err := syscall.Mmap(
			-1, 0, size,
			syscall.PROT_READ|syscall.PROT_WRITE,
			syscall.MAP_ANON|syscall.MAP_PRIVATE,
		)
		if err != nil {
			return nil, fmt.Errorf("mmap failed for size %d: %w", size, err)
		}
		b.data = data
		b.mmaped = true

		// Критически важно: GC не знает об mmap-памяти.
		// Без финализатора — гарантированная утечка памяти уровня ОС.
		// runtime.SetFinalizer вызывается когда *block становится недостижим.
		runtime.SetFinalizer(b, func(blk *block) {
			_ = syscall.Munmap(blk.data)
		})
	} else {
		// Для малых блоков используем обычный heap.
		// GC сам освободит память, финализатор не нужен.
		b.data = make([]byte, size)
	}

	return b, nil
}

// alloc выделяет size байт внутри блока с учётом выравнивания.
// Возвращает nil если в блоке недостаточно места.
//
// Bump pointer allocation: просто сдвигаем offset — это O(1) без блокировок
// (если вызывается под мьютексом Arena).
func (b *block) alloc(size, align int) []byte {
	// Выравниваем текущий offset.
	aligned := alignUp(b.offset, align)
	end := aligned + size

	if end > len(b.data) {
		return nil
	}

	b.offset = end
	// Возвращаем срез в общем буфере. Это БЕЗОПАСНО пока Arena жива.
	// После Reset() или финализации этот срез становится ОПАСНЫМ.
	return b.data[aligned:end]
}

// reset сбрасывает offset без освобождения памяти — переиспользуем блок.
func (b *block) reset() {
	// Обнуляем данные для безопасности (защита от use-after-reset).
	// В продакшне можно убрать для скорости, если гарантируется корректность использования.
	for i := range b.data[:b.offset] {
		b.data[i] = 0
	}
	b.offset = 0
}

// ────────────────────────────────────────────────────────────────────────────
// Arena — основной аллокатор
// ────────────────────────────────────────────────────────────────────────────

// Arena — region-based аллокатор памяти.
//
// Аллокации внутри арены живут ровно столько, сколько живёт сама арена.
// Reset() инвалидирует ВСЕ указатели, выданные ареной — это не баг, а фича:
// именно это обеспечивает O(1) освобождение всей памяти.
//
// Безопасность конкурентного доступа: Arena защищена мьютексом,
// несколько горутин могут аллоцировать одновременно.
//
// Типичный сценарий использования:
//
//	arena := NewArena(4 * 1024 * 1024) // 4MB блоки
//	defer arena.Reset()
//
//	buf, _ := arena.Allocate(256)
//	// используем buf...
//	// после Reset() buf использовать НЕЛЬЗЯ
type Arena struct {
	mu        sync.Mutex
	blocks    []*block
	blockSize int
	stats     Stats
}

// Stats содержит статистику использования арены.
type Stats struct {
	TotalAllocated int64 // суммарно выделено байт
	BlockCount     int   // количество блоков
	ResetCount     int   // количество сбросов
}

// NewArena создаёт новую арену с заданным размером блока.
//
// blockSize определяет размер каждого блока памяти. Оптимальный размер
// зависит от паттерна аллокаций: большие блоки снижают накладные расходы
// на выделение новых блоков, но увеличивают потребление памяти.
//
// Рекомендуемые значения:
//   - Мелкие объекты (< 1KB): blockSize = 1-4 MB
//   - Средние объекты (< 64KB): blockSize = 16-64 MB (автоматически перейдёт на mmap)
func NewArena(blockSize int) *Arena {
	if blockSize <= 0 {
		blockSize = 4 * 1024 * 1024 // 4MB по умолчанию
	}
	// Выравниваем blockSize до страницы памяти для эффективной работы с mmap.
	blockSize = alignUp(blockSize, 4096)

	return &Arena{
		blockSize: blockSize,
	}
}

// Allocate выделяет size байт с выравниванием по умолчанию (8 байт).
//
// Возвращаемый срез валиден до следующего вызова Reset().
// После Reset() использование среза является undefined behavior.
func (a *Arena) Allocate(size int) ([]byte, error) {
	return a.AllocateAligned(size, defaultAlignment)
}

// AllocateAligned выделяет size байт с заданным выравниванием.
//
// align должен быть степенью двойки. Используйте unsafe.Alignof(T{})
// для получения корректного выравнивания конкретного типа.
func (a *Arena) AllocateAligned(size, align int) ([]byte, error) {
	if size <= 0 {
		return nil, errors.New("arena: allocation size must be positive")
	}
	if align <= 0 || (align&(align-1)) != 0 {
		return nil, fmt.Errorf("arena: alignment %d must be a positive power of two", align)
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	// Пробуем аллоцировать в последнем блоке (быстрый путь).
	if len(a.blocks) > 0 {
		if buf := a.blocks[len(a.blocks)-1].alloc(size, align); buf != nil {
			a.stats.TotalAllocated += int64(size)
			return buf, nil
		}
	}

	// Медленный путь: нужен новый блок.
	// Размер блока должен вмещать запрошенный объект + возможный padding выравнивания.
	newBlockSize := a.blockSize
	needed := alignUp(size, align)
	if needed > newBlockSize {
		// Объект больше стандартного блока — выделяем блок под него отдельно.
		newBlockSize = alignUp(needed, 4096)
	}

	blk, err := newBlock(newBlockSize)
	if err != nil {
		return nil, fmt.Errorf("arena: failed to allocate new block: %w", err)
	}

	a.blocks = append(a.blocks, blk)
	a.stats.BlockCount++

	buf := blk.alloc(size, align)
	if buf == nil {
		// Этого не должно происходить: мы только что создали блок достаточного размера.
		return nil, errors.New("arena: internal error: alloc failed in fresh block")
	}

	a.stats.TotalAllocated += int64(size)
	return buf, nil
}

// Reset освобождает все аллокации арены за O(1).
//
// После Reset() все указатели, выданные ареной, становятся НЕВАЛИДНЫМИ.
// Использование их является undefined behavior и может привести к data corruption.
//
// Блоки памяти НЕ возвращаются ОС — они переиспользуются при следующих аллокациях.
// Это ключевая оптимизация: мы избегаем дорогостоящих системных вызовов.
func (a *Arena) Reset() {
	a.mu.Lock()
	defer a.mu.Unlock()

	for _, blk := range a.blocks {
		blk.reset()
	}
	a.stats.ResetCount++
	// Намеренно НЕ очищаем a.blocks — переиспользуем выделенную память.
}

// Free полностью освобождает арену, возвращая mmap-память ОС.
//
// После Free() арена не должна использоваться.
// Вызывайте Free() когда арена больше не нужна, особенно при работе с mmap-блоками.
func (a *Arena) Free() {
	a.mu.Lock()
	defer a.mu.Unlock()

	for _, blk := range a.blocks {
		if blk.mmaped {
			// Удаляем финализатор — мы сами освобождаем память.
			// Без этого вызова GC попытается вызвать munmap повторно → SIGSEGV.
			runtime.SetFinalizer(blk, nil)
			_ = syscall.Munmap(blk.data)
			blk.data = nil
		}
	}
	a.blocks = nil
}

// Stats возвращает статистику использования арены.
func (a *Arena) Stats() Stats {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stats
}

// ────────────────────────────────────────────────────────────────────────────
// Типизированные аллокации через unsafe + reflect
// ────────────────────────────────────────────────────────────────────────────

// New аллоцирует в арене объект типа T и возвращает указатель на него.
//
// Пример использования:
//
//	type Point struct{ X, Y float64 }
//	p := arena.New[Point](a)
//	p.X = 1.0
//
// ⚠️  Критическое ограничение: T не должен содержать указатели, срезы, маппы
// или строки, которые указывают за пределы арены. GC не отслеживает указатели
// внутри арены, что может привести к сбору живых объектов.
//
// Безопасные типы: числовые типы, массивы числовых типов, struct из числовых типов.
// Опасные типы: string, []T, map, chan, interface{}, *T (если T вне арены).
func New[T any](a *Arena) (*T, error) {
	var zero T
	t := reflect.TypeOf(zero)

	size := int(t.Size())
	align := int(t.Align())

	buf, err := a.AllocateAligned(size, align)
	if err != nil {
		return nil, err
	}

	// Конвертируем []byte в *T через unsafe.
	// Это законно по спецификации unsafe: данные уже выровнены,
	// размер совпадает, lifetime контролируется ареной.
	//nolint:gosec
	ptr := (*T)(unsafe.Pointer(&buf[0]))
	return ptr, nil
}

// NewSlice аллоцирует в арене срез из n элементов типа T.
//
// Возвращаемый срез backed той же памятью арены.
// Те же ограничения по типам T, что и для New[T].
func NewSlice[T any](a *Arena, n int) ([]T, error) {
	if n <= 0 {
		return nil, errors.New("arena: slice length must be positive")
	}

	var zero T
	t := reflect.TypeOf(zero)

	size := int(t.Size()) * n
	align := int(t.Align())

	buf, err := a.AllocateAligned(size, align)
	if err != nil {
		return nil, err
	}

	// Конструируем SliceHeader вручную, чтобы получить []T поверх нашей памяти.
	// reflect.SliceHeader устарел, используем более корректный способ через unsafe.Slice.
	//nolint:gosec
	slice := unsafe.Slice((*T)(unsafe.Pointer(&buf[0])), n)
	return slice, nil
}

// ────────────────────────────────────────────────────────────────────────────
// ArenaPool — пул арен для переиспользования между запросами
// ────────────────────────────────────────────────────────────────────────────

// ArenaPool управляет пулом арен для переиспользования.
//
// Паттерн использования в HTTP-сервере или worker pool:
//
//	pool := NewArenaPool(4 * 1024 * 1024)
//
//	// В горутине:
//	a := pool.Get()
//	defer pool.Put(a)
//	// используем арену для обработки запроса...
type ArenaPool struct {
	pool      sync.Pool
	blockSize int
}

// NewArenaPool создаёт пул арен с заданным размером блока.
func NewArenaPool(blockSize int) *ArenaPool {
	ap := &ArenaPool{blockSize: blockSize}
	ap.pool = sync.Pool{
		New: func() any {
			return NewArena(blockSize)
		},
	}
	return ap
}

// Get извлекает арену из пула или создаёт новую.
func (ap *ArenaPool) Get() *Arena {
	return ap.pool.Get().(*Arena)
}

// Put сбрасывает арену и возвращает её в пул.
//
// ВАЖНО: после Put() все указатели, выданные ареной, невалидны.
func (ap *ArenaPool) Put(a *Arena) {
	a.Reset()
	ap.pool.Put(a)
}

// ────────────────────────────────────────────────────────────────────────────
// JSON-парсер как пример использования
// ────────────────────────────────────────────────────────────────────────────

// ParseJSONInArena парсит JSON в буфер из арены вместо heap.
//
// Демонстрирует паттерн: арена как scratch-space для промежуточных аллокаций.
// После обработки данных вся память освобождается одним Reset().
func ParseJSONInArena(a *Arena, jsonData []byte, v any) error {
	// Выделяем буфер для копии входных данных в арене,
	// чтобы json.Unmarshal работал с нашей памятью.
	buf, err := a.Allocate(len(jsonData))
	if err != nil {
		return fmt.Errorf("arena: failed to allocate json buffer: %w", err)
	}
	copy(buf, jsonData)

	// json.Unmarshal всё равно аллоцирует внутренние структуры через GC —
	// это ограничение стандартной библиотеки. Для полного контроля нужен
	// кастомный JSON-парсер (например, github.com/valyala/fastjson).
	return json.Unmarshal(buf, v)
}
