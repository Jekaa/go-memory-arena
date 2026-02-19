# 🧠 Memory Arena Manager

Region-based аллокатор памяти для Go с поддержкой `mmap`, типизированных аллокаций и пула арен. Разработан для высоконагруженных систем, где стандартный GC создаёт неприемлемые задержки.

---

## Содержание

- [Зачем нужна арена](#зачем-нужна-арена)
- [Архитектура](#архитектура)
- [Быстрый старт](#быстрый-старт)
- [API](#api)
- [Примеры использования](#примеры-использования)
- [Производительность](#производительность)
- [Безопасность](#безопасность)
- [Ограничения](#ограничения)
- [Альтернативы](#альтернативы)

---

## Зачем нужна арена

Стандартный аллокатор Go создаёт давление на GC при большом количестве мелких аллокаций. Типичные симптомы:

```
gc 14 @10.001s 12%: 0.6+18+0.5 ms clock, 4.8+36/144/288+4.0 ms cpu, 512->512->256 MB, 512 MB goal
```

Арена решает проблему через **bump pointer allocation**:
- GC видит несколько больших блоков вместо миллионов мелких объектов
- Аллокация — это O(1) сдвиг указателя, без системных вызовов
- `Reset()` освобождает всё за O(1) без обхода объектов

**Когда использовать:**
- Парсинг JSON / protobuf с тысячами мелких объектов за запрос
- Worker pool, где каждый воркер обрабатывает один запрос целиком
- STW-паузы GC > 10ms при `GODEBUG=gctrace=1`

**Когда НЕ использовать:**
- Объекты живут дольше одного запроса / транзакции
- Нужно освобождать отдельные объекты, а не всё сразу
- Типы содержат указатели на heap-данные

---

## Архитектура

```
Arena
├── blocks []*block          ← цепочка блоков, расширяется автоматически
│   ├── data []byte          ← непрерывный регион памяти (heap или mmap)
│   ├── offset int           ← bump pointer — текущая позиция аллокации
│   └── mmaped bool          ← флаг для корректного освобождения
├── blockSize int            ← размер блока по умолчанию
└── sync.Mutex               ← защита от конкурентного доступа
```

**Ключевые решения:**

| Решение | Обоснование |
|---------|-------------|
| Bump pointer | O(1) аллокация, нет фрагментации |
| Цепочка блоков | Автоматическое расширение без реаллокации |
| `mmap` для блоков ≥ 32MB | Память невидима GC-сканеру, снижает STW |
| `runtime.SetFinalizer` | Страховка от утечки mmap-памяти при забытом `Free()` |
| Дженерики `New[T]` | Типобезопасный API без ручных приведений типов |

---

## Быстрый старт

### Установка

```bash
go get github.com/yourorg/arena
```

### Минимальный пример

```go
package main

import (
    "fmt"
    "github.com/yourorg/arena"
)

func main() {
    // Создаём арену с блоками по 4MB
    a := arena.NewArena(4 * 1024 * 1024)
    defer a.Free() // возвращаем mmap-память ОС

    // Выделяем сырые байты
    buf, err := a.Allocate(256)
    if err != nil {
        panic(err)
    }
    copy(buf, "hello, arena!")

    // Сбрасываем всё за O(1)
    // После Reset() buf использовать НЕЛЬЗЯ
    a.Reset()

    fmt.Println(a.Stats())
}
```

---

## API

### `Arena`

```go
// Создать арену с заданным размером блока.
// blockSize <= 0 → используется 4MB по умолчанию.
func NewArena(blockSize int) *Arena

// Выделить size байт с выравниванием 8 байт.
func (a *Arena) Allocate(size int) ([]byte, error)

// Выделить size байт с явным выравниванием (должно быть степенью двойки).
func (a *Arena) AllocateAligned(size, align int) ([]byte, error)

// Сбросить все аллокации за O(1). Блоки памяти НЕ возвращаются ОС.
// Инвалидирует ВСЕ ранее выданные указатели.
func (a *Arena) Reset()

// Полностью освободить арену, вернуть mmap-память ОС.
// После вызова арена не должна использоваться.
func (a *Arena) Free()

// Получить статистику использования.
func (a *Arena) Stats() Stats
```

### Типизированные аллокации (generics)

```go
// Аллоцировать объект типа T в арене.
// T должен быть "plain data" без указателей на heap.
func New[T any](a *Arena) (*T, error)

// Аллоцировать срез из n элементов типа T в арене.
func NewSlice[T any](a *Arena, n int) ([]T, error)
```

### `ArenaPool`

```go
// Создать пул арен для переиспользования между запросами.
func NewArenaPool(blockSize int) *ArenaPool

// Получить арену из пула (или создать новую).
func (ap *ArenaPool) Get() *Arena

// Сбросить арену и вернуть в пул.
// После Put() все указатели арены невалидны.
func (ap *ArenaPool) Put(a *Arena)
```

---

## Примеры использования

### HTTP-сервер с пулом арен

```go
var pool = arena.NewArenaPool(4 * 1024 * 1024)

func handleRequest(w http.ResponseWriter, r *http.Request) {
    a := pool.Get()
    defer pool.Put(a) // Reset + возврат в пул после запроса

    body, _ := io.ReadAll(r.Body)

    // Парсим JSON, используя арену как scratch-space
    var payload RequestPayload
    if err := arena.ParseJSONInArena(a, body, &payload); err != nil {
        http.Error(w, err.Error(), http.StatusBadRequest)
        return
    }

    // Аллоцируем рабочие структуры в арене
    items, err := arena.NewSlice[Item](a, len(payload.Items))
    if err != nil {
        http.Error(w, err.Error(), http.StatusInternalServerError)
        return
    }

    // ... обрабатываем запрос ...
    // После return: pool.Put вызывает Reset(), всё освобождается мгновенно
    _ = items
}
```

### Типизированные объекты в арене

```go
type Vector3 struct {
    X, Y, Z float64
}

a := arena.NewArena(1024 * 1024)
defer a.Free()

// Аллоцируем одиночный объект
v, err := arena.New[Vector3](a)
if err != nil {
    log.Fatal(err)
}
v.X, v.Y, v.Z = 1.0, 2.0, 3.0

// Аллоцируем срез из 1000 векторов
vectors, err := arena.NewSlice[Vector3](a, 1000)
if err != nil {
    log.Fatal(err)
}
for i := range vectors {
    vectors[i].X = float64(i)
}
```

### Явное выравнивание для SIMD

```go
// AVX-512 требует 64-байтового выравнивания
buf, err := a.AllocateAligned(1024, 64)
if err != nil {
    log.Fatal(err)
}
// buf гарантированно выровнен по 64 байтам
```

### Мониторинг использования

```go
a := arena.NewArena(4 * 1024 * 1024)

// ... аллокации ...

stats := a.Stats()
fmt.Printf("Блоков: %d\n", stats.BlockCount)
fmt.Printf("Выделено: %d MB\n", stats.TotalAllocated/1024/1024)
fmt.Printf("Сбросов: %d\n", stats.ResetCount)
```

---

## Производительность

Результаты бенчмарков на Apple M2 (go1.22):

```
BenchmarkArena-8     50000000    23.4 ns/op    0 B/op    0 allocs/op
BenchmarkHeap-8       5000000   187.2 ns/op   64 B/op    1 allocs/op
```

**Разница в ~8x** за счёт:
- Отсутствия системных вызовов (bump pointer vs `runtime.mallocgc`)
- Нулевого давления на GC
- Cache-friendly последовательного размещения объектов

Запуск бенчмарков:

```bash
go test -bench=. -benchmem -benchtime=5s ./...
```

Профилирование GC-пауз:

```bash
GODEBUG=gctrace=1 go run ./cmd/server 2>&1 | grep "^gc"
```

---

## Безопасность

### ✅ Безопасные типы для `New[T]` / `NewSlice[T]`

```go
// ✅ Числовые типы
arena.New[int64](a)
arena.New[float64](a)

// ✅ Struct из числовых типов
type Point struct{ X, Y float64 }
arena.New[Point](a)

// ✅ Массивы числовых типов
type Matrix [4][4]float32
arena.New[Matrix](a)
```

### ❌ Опасные типы (не использовать в арене)

```go
// ❌ Строки (header указывает в heap)
arena.New[string](a)

// ❌ Срезы (header указывает в heap)
type BadStruct struct { Items []int }
arena.New[BadStruct](a)

// ❌ Маппы, каналы, интерфейсы
arena.New[map[string]int](a)
```

> **Почему это важно:** GC не сканирует mmap-память в поисках указателей. Если объект в арене содержит указатель на heap-данные, GC может собрать эти данные, считая их недостижимыми. Результат — use-after-free с непредсказуемым поведением.

### Работа с `unsafe`

Внутри пакета используются:
- `unsafe.Pointer` для конвертации `[]byte → *T` — законно, т.к. данные выровнены и размер совпадает
- `unsafe.Slice` для построения `[]T` поверх арена-памяти
- `syscall.Mmap` / `syscall.Munmap` для управления mmap-блоками

Весь `unsafe`-код изолирован внутри пакета и не экспортируется.

---

## Ограничения

- **Нет освобождения отдельных объектов** — только `Reset()` для всей арены целиком
- **Нет деструкторов** — `io.Closer` и аналогичные интерфейсы не вызываются
- **Опасные типы** — типы с указателями на heap могут вызвать use-after-free (см. выше)
- **`mmap` только на Linux/macOS** — на Windows используется стандартный heap
- **Инвалидация после `Reset()`** — все выданные срезы и указатели становятся невалидными

---

## Альтернативы

| Решение | Когда подходит |
|---------|---------------|
| `sync.Pool` | Переиспользование объектов без контроля времени жизни; встроен в runtime |
| `go1.21 arena` (experimental) | Официальная экспериментальная поддержка в Go runtime |
| `github.com/valyala/fastjson` | Парсинг JSON без аллокаций (специализированное решение) |
| `cgo` + `jemalloc` | Полный контроль над аллокатором; CGO overhead ~60ns/вызов |
| Стандартный `make([]byte, n)` | Если GC-паузы не являются проблемой |

---

## Требования

- Go 1.21+ (для дженериков `New[T]`)
- Linux или macOS (для `mmap`-поддержки больших блоков)
- CGO не требуется

## Лицензия

MIT
