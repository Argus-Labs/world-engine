# Entities, components, and queries

Archetype structs, `cardinal.Entity`, `cardinal.Search`, `w.Contains[A]()`, `w.Exact[A]()`,
`w.Create[A]()`, and `w.Entity(id)` are replaced by typed `cardinal.Component[T]` handles,
plain `cardinal.EntityID` values, and typed queries (`Query`, `Query2`, `Query3`, `Query4`).

## Queries

Build typed queries from your `Component[T]` handles:

```go
// v0.17 / v0.18
type Player struct {
	Tag    component.PlayerTag
	Health component.Health
}
players := w.Exact[Player]()
for e := range players.Iter() {
	hp := e.Get[component.Health]()
	hp.HP -= 10
	e.Set(hp)
}

// Current
players := cardinal.Query2(tags, healths).Exact()
for id, p := range players.All() {
	p.B.HP -= 10 // Mutates storage directly; no Set call needed.
	_ = id
}
```

- Single component: iterate `healths.All()` directly (yields `EntityID, *Health`), or use
  `cardinal.Query(tags).With(healths).Without(dead)`.
- 2–4 components: `cardinal.Query2(a, b)`, `Query3(a, b, c)`, `Query4(a, b, c, d)` yield
  `(EntityID, Pair/Triple/Quad)` with `.A`, `.B`, `.C`, `.D` pointers (`*A`, `*B`, ...), or use
  `.Each(func(id, a, b) { ... })` for zero-overhead callbacks.
- 5+ components: use `Query4(a, b, c, d).With(e)` and call `eHandle.MustGet(id)` inside the loop,
  or `cardinal.Query(a, b, c, d, e)`.
- All live entities: `w.Entities()` returns an `EntityQuery` matching every live entity
  (`w.Entities().Count()` is O(1)).

## Mapping

| v0.16.7 / v0.17–v0.18                                 | Current API                                                                  |
| ----------------------------------------------------- | ---------------------------------------------------------------------------- |
| `e := w.Create[A]()` then `e.Set(a); e.Set(b)`        | `id := w.Create(); compsA.Set(id, a); compsB.Set(id, b)`                     |
| `e.ID()` / `w.Entity(id)`                             | `id` is already a `cardinal.EntityID`; no `Entity` handle exists             |
| `e.Alive()` / `w.Entity(id).Alive()`                  | `w.Alive(id)`                                                                |
| `e.Destroy()` / `w.Entity(id).Destroy()`              | `w.Destroy(id)`                                                              |
| `e.Has[C]()`                                          | `compsC.Has(id)`                                                             |
| `v := e.Get[C]()` (value copy)                        | `p := compsC.MustGet(id)` or `p, ok := compsC.Get(id)` (direct `*C` pointer) |
| `e.Set(v)`                                            | `compsC.Set(id, v)` (returns `*C`; mutating `*C` in place needs no `Set`)    |
| `e.Remove[C]()`                                       | `compsC.Remove(id)`                                                          |
| `w.Contains[A]().Iter()`                              | `cardinal.Query2(a, b).All()` (or `a.All()`, `Query`, `Query3`, `Query4`)    |
| `w.Exact[A]().Iter()`                                 | `cardinal.Query2(a, b).Exact().All()`                                        |
| `w.Contains[A]().GetByID(id)`                         | `a, b, ok := q.Get(id)` (or `q.Has(id)` on `EntityQuery`)                    |
| `w.Contains[A]().Single()`                            | `id, a, b, err := q.Single()` (or `id, p, err := compsC.Single()`)           |
| `w.Contains[A]().Filter(fn).Limit(n)`                 | `if !pred(...) { continue }` and `break` inside the `for ... range q.All()`  |
| helper param `cardinal.Entity` or `cardinal.Ref[C]`   | `cardinal.EntityID` plus the `Component[C]` handles it touches               |
| helper param `cardinal.Search`                        | `cardinal.EntityQuery` or `cardinal.PairQuery[A, B]` etc. (all value types)  |

## Component data and storage rules

- Components are plain Go structs (no `Name()` required unless pinning a wire/snapshot name or
  using an instantiated generic type).
- Plain Go slices (`[]T`), maps (`map[K]V`), and non-cyclic pointers (`*T`) are allowed alongside
  `immutable.Slice[T]` and `immutable.Map[K, V]`.
- **Exclusive ownership:** never share the same backing slice, map, or pointer between two
  entities/components. `TestWorld` and DST detect shared mutable references and fail loudly.
- **Plain Go maps iterate in random order:** sort keys (`slices.Sorted(maps.Keys(m))`) whenever
  iteration order affects state or outputs, or use `immutable.Map[K, V]`.
- **No recursive mutable cycles:** recursive `*T`, `[]T`, or `map[K]V` cycles are rejected at
  registration. Trees via `immutable.Slice`/`immutable.Map` are allowed.
- **Pointer lifetime:** never retain a `*T` across `Remove`, `Destroy`, snapshot restore, or
  world reset. Outside `-tags release`, freed slots are quarantined and writing through a stale
  `*T` panics at end of tick.
- `EntityID` is a 64-bit `(generation << 32) | index` value; a destroyed entity's ID never
  resolves to a new entity reusing its index. Do not narrow to `uint32` or pass across worlds.

## Errors

| You see                                                               | Fix                                                                 |
| --------------------------------------------------------------------- | ------------------------------------------------------------------- |
| `undefined: cardinal.Entity` / `cardinal.Search` / `cardinal.Ref`     | Use `cardinal.EntityID`, `Component[T]`, and `Query`/`Query2`–`Query4` |
| `w.Contains undefined` / `w.Exact undefined` / `w.Entity undefined`   | Use `cardinal.Query*` and `Component[T]` handles                    |
| `too many type arguments` on `w.Create[A]()`                          | `id := w.Create()` takes no type args; attach components with `Set` |
| panic `zero Component[T] handle`                                      | Obtain the handle from `w.RegisterComponent[T]()` or `w.Component[T]()` |
| panic `stale pointer write` at end of tick                            | Do not write through `*T` after `Remove` or `Destroy`               |
| panic `aliased mutable reference` in `TestWorld` / DST                | Clone slices/maps/pointers so each component exclusively owns its data |
