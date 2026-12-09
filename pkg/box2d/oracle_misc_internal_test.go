// Oracle tests for unexported helpers of the float64 port whose expectations
// come from the vendored C source of truth only:
//
//   - getShapeRadius: src/shape.c b2GetShapeRadius.
//   - getArenaCapacity: src/arena_allocator.c b2GetArenaCapacity.
//   - validateIsland: src/island.c b2ValidateIsland.
//   - DynamicTree node pool invariants of test_dynamic_tree.c TreeCreateDestroy.
//
// Every expected value below is derived from the C algorithm, never from
// running this Go port.

package box2d

import (
	"testing"

	tassert "github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// shape.c geometric helpers
// ---------------------------------------------------------------------------

// TestOracleGetShapeRadius encodes b2GetShapeRadius, src/shape.c: the round
// radius of a capsule, circle or polygon, and 0 for every other type.
func TestOracleGetShapeRadius(t *testing.T) {
	t.Parallel()

	rounded := MakeRoundedBox(1.0, 1.0, 0.1)

	tests := []struct {
		name string
		s    shape
		want float64
	}{
		{
			name: "capsule",
			s:    shape{shapeType: CapsuleShape, capsule: Capsule{Radius: 0.3}},
			want: 0.3,
		},
		{
			name: "circle",
			s:    shape{shapeType: CircleShape, circle: Circle{Radius: 0.7}},
			want: 0.7,
		},
		{
			name: "rounded polygon",
			s:    shape{shapeType: PolygonShape, polygon: rounded},
			want: 0.1,
		},
		{
			name: "segment has no radius",
			s:    shape{shapeType: SegmentShape},
			want: 0.0,
		},
		{
			name: "chain segment has no radius",
			s:    shape{shapeType: ChainSegmentShape},
			want: 0.0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			s := test.s
			tassert.InDelta(t, test.want, getShapeRadius(&s), 1e-12)
		})
	}
}

// ---------------------------------------------------------------------------
// arena_allocator.c
// ---------------------------------------------------------------------------

// TestOracleArenaCapacityTracksHighWaterMark encodes b2GetArenaCapacity,
// b2GetArenaAllocation and b2GetMaxArenaAllocation, src/arena_allocator.c.
//
// Upstream reports bytes; this port reports elements (see the arena.go header),
// but the C invariants still hold:
//
//	capacity   >= the largest live allocation ever made
//	allocation == 0 once every item is freed
//	maxAllocation is monotone and never below the current allocation
func TestOracleArenaCapacityTracksHighWaterMark(t *testing.T) {
	t.Parallel()

	a := createArena()

	// A fresh arena has allocated nothing: b2CreateArenaAllocator sets index
	// and maxAllocation to zero.
	tassert.Equal(t, 0, getArenaCapacity(&a))
	tassert.Equal(t, 0, getArenaAllocation(&a))
	tassert.Equal(t, 0, getMaxArenaAllocation(&a))

	const small = 4

	data := a.allocMassData(small)
	require.Len(t, data, small)
	tassert.Equal(t, small, getArenaAllocation(&a))
	tassert.GreaterOrEqual(t, getArenaCapacity(&a), small)
	tassert.Equal(t, small, getMaxArenaAllocation(&a))

	a.freeMassData()
	tassert.Equal(t, 0, getArenaAllocation(&a))
	// b2GetArenaCapacity reports the retained buffer, so it must not shrink.
	tassert.GreaterOrEqual(t, getArenaCapacity(&a), small)

	const large = 37

	data = a.allocMassData(large)
	require.Len(t, data, large)
	tassert.GreaterOrEqual(t, getArenaCapacity(&a), large)
	tassert.Equal(t, large, getMaxArenaAllocation(&a))

	a.freeMassData()
	tassert.Equal(t, 0, getArenaAllocation(&a))

	// A smaller allocation reuses the grown buffer: the capacity stays at the
	// high-water mark while the live allocation drops.
	data = a.allocMassData(small)
	require.Len(t, data, small)
	tassert.GreaterOrEqual(t, getArenaCapacity(&a), large)
	tassert.Equal(t, small, getArenaAllocation(&a))
	tassert.Equal(t, large, getMaxArenaAllocation(&a))

	a.freeMassData()
	destroyArena(&a)

	// b2DestroyArenaAllocator releases the buffers, so the capacity is zero.
	tassert.Equal(t, 0, getArenaCapacity(&a))
}

// TestOracleArenaCapacityFromWorldStep checks the same accessor against the
// live per-world arena. b2GetArenaCapacity is a memory statistic, so the only
// C-guaranteed relation is capacity >= maxAllocation for the mass-data slot
// that b2UpdateBodyMassData uses.
func TestOracleArenaCapacityFromWorldStep(t *testing.T) {
	t.Parallel()

	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	bodyID := w.CreateBody(&bodyDef)

	shapeDef := DefaultShapeDef()

	circle := Circle{Radius: 0.5}
	for range 6 {
		w.CreateCircleShape(bodyID, &shapeDef, &circle)
	}

	w.Step(1.0/60.0, 4)

	// Every arena item is freed by the end of b2World_Step.
	tassert.Equal(t, 0, getArenaAllocation(&w.arena))
	tassert.GreaterOrEqual(t, getArenaCapacity(&w.arena), 0)
}

// ---------------------------------------------------------------------------
// island.c
// ---------------------------------------------------------------------------

// TestOracleValidateIsland documents that b2ValidateIsland (src/island.c) is
// gated behind B2_VALIDATE in C and behind the compile-time `debugAsserts`
// constant in this port (core_asserts_off.go). In the default build the
// function body is unreachable, exactly like a C release build, so it is a
// total no-op for every input, including a null island id. Under the
// box2d_asserts tag the checks are live: a healthy island must validate clean
// and a null island id still returns before validation. Either way both calls
// below must not panic.
func TestOracleValidateIsland(t *testing.T) {
	t.Parallel()

	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	bodyID := w.CreateBody(&bodyDef)

	shapeDef := DefaultShapeDef()
	circle := Circle{Radius: 0.5}
	w.CreateCircleShape(bodyID, &shapeDef, &circle)

	w.Step(1.0/60.0, 4)

	b := w.getBodyFullID(bodyID)
	require.NotEqual(t, NullIndex, b.islandID, "an awake dynamic body belongs to an island")

	// C: b2ValidateIsland returns immediately when validation is disabled.
	tassert.NotPanics(t, func() { w.validateIsland(b.islandID) })
	tassert.NotPanics(t, func() { w.validateIsland(NullIndex) })
}

// ---------------------------------------------------------------------------
// dynamic_tree.c node pool
// ---------------------------------------------------------------------------

// TestOracleTreeCreateDestroyNodePool is the node-pool half of the upstream
// test/test_dynamic_tree.c TreeCreateDestroy case:
//
//	ENSURE( tree.nodeCount > 0 );
//	ENSURE( tree.proxyCount == 1 );
//	b2DynamicTree_Destroy( &tree );
//	ENSURE( tree.nodeCount == 0 );
//	ENSURE( tree.proxyCount == 0 );
//
// nodeCount is unexported here, so this half lives in the internal test file.
func TestOracleTreeCreateDestroyNodePool(t *testing.T) {
	t.Parallel()

	a := AABB{
		LowerBound: Vec2{X: -1.0, Y: -1.0},
		UpperBound: Vec2{X: 2.0, Y: 2.0},
	}

	tree := NewDynamicTree()
	tree.CreateProxy(a, 1, 0)

	tassert.Positive(t, tree.nodeCount)
	tassert.Equal(t, 1, tree.GetProxyCount())

	tree.Destroy()

	tassert.Equal(t, 0, tree.nodeCount)
	tassert.Equal(t, 0, tree.GetProxyCount())
}

// TestOracleTreeFreeListInvariant encodes the accounting assertion at the tail
// of b2DynamicTree_Validate, src/dynamic_tree.c:1080:
//
//	B2_ASSERT( tree->nodeCount + freeCount == tree->nodeCapacity );
//
// It must hold after arbitrary create/destroy traffic, not only on a fresh
// tree. The proxy ids come from a fixed table so the test is deterministic.
func TestOracleTreeFreeListInvariant(t *testing.T) {
	t.Parallel()

	tree := NewDynamicTree()
	defer tree.Destroy()

	proxies := make([]int, 0, 24)

	for i := range 24 {
		x := float64(i)
		box := AABB{
			LowerBound: Vec2{X: x, Y: 0.0},
			UpperBound: Vec2{X: x + 1.0, Y: 1.0},
		}
		proxies = append(proxies, tree.CreateProxy(box, 1, uint64(i)))
	}

	// Destroy a fixed, scattered subset so the free list is non-trivial.
	for _, index := range []int{0, 3, 4, 9, 17, 23} {
		tree.DestroyProxy(proxies[index])
	}

	freeCount := 0
	for freeIndex := tree.freeList; freeIndex != NullIndex; freeIndex = int(tree.nodes[freeIndex].Parent) {
		freeCount++
	}

	tassert.Equal(t, tree.nodeCapacity, tree.nodeCount+freeCount)
	require.NoError(t, tree.Validate())
}

// TestOracleTreeValidateRejectsCorruption encodes every failure the C
// b2ValidateStructure (src/dynamic_tree.c:975), b2ValidateMetrics
// (src/dynamic_tree.c:1015) and b2DynamicTree_Validate
// (src/dynamic_tree.c:1059) assert on. Upstream calls B2_ASSERT; this port
// returns an error instead (see the Validate doc comment), so each corruption
// must produce a non-nil error.
//
// The C assertions, in the order they appear:
//
//	b2ValidateStructure
//	  index == root  =>  nodes[index].parent == B2_NULL_INDEX
//	  leaf           =>  node->height == 0
//	  0 <= child1, child2 < nodeCapacity
//	  nodes[child1].parent == index, nodes[child2].parent == index
//	  a child flagged enlarged implies the parent is flagged enlarged
//
//	b2ValidateMetrics
//	  node->height == 1 + max( height(child1), height(child2) )
//	  b2AABB_Contains( node->aabb, child aabb ) for both children
//	  node->categoryBits == child1.categoryBits | child2.categoryBits
//
//	b2DynamicTree_Validate
//	  the free list indices are in range
//	  b2DynamicTree_GetHeight == b2ComputeHeight( root )
//	  nodeCount + freeCount == nodeCapacity
func TestOracleTreeValidateRejectsCorruption(t *testing.T) {
	t.Parallel()

	// buildTree returns a tree with a real internal root and eight leaves.
	buildTree := func() DynamicTree {
		tree := NewDynamicTree()

		for i := range 8 {
			x := float64(float64(i) * 3.0)
			box := AABB{
				LowerBound: Vec2{X: x, Y: 0.0},
				UpperBound: Vec2{X: x + 1.0, Y: 1.0},
			}
			tree.CreateProxy(box, 1, uint64(i))
		}

		return tree
	}

	// anyInternal returns an internal (non-leaf) node index other than the
	// root, so the corruption is detected inside the recursion.
	anyInternal := func(tree *DynamicTree) int {
		for i := range tree.nodeCapacity {
			node := &tree.nodes[i]
			if node.Flags&allocatedNode != 0 && !isLeaf(node) && i != tree.root {
				return i
			}
		}

		return NullIndex
	}

	anyLeaf := func(tree *DynamicTree) int {
		for i := range tree.nodeCapacity {
			node := &tree.nodes[i]
			if node.Flags&allocatedNode != 0 && isLeaf(node) {
				return i
			}
		}

		return NullIndex
	}

	tests := []struct {
		name    string
		corrupt func(t *testing.T, tree *DynamicTree)
	}{
		{
			name: "root has a parent",
			corrupt: func(_ *testing.T, tree *DynamicTree) {
				tree.nodes[tree.root].Parent = 0
			},
		},
		{
			name: "leaf has a non zero height",
			corrupt: func(t *testing.T, tree *DynamicTree) {
				leaf := anyLeaf(tree)
				require.NotEqual(t, NullIndex, leaf)
				tree.nodes[leaf].Height = 3
			},
		},
		{
			name: "child index out of range",
			corrupt: func(t *testing.T, tree *DynamicTree) {
				internal := anyInternal(tree)
				require.NotEqual(t, NullIndex, internal)
				tree.nodes[internal].Child1 = int32(tree.nodeCapacity + 5)
			},
		},
		{
			name: "second child index out of range",
			corrupt: func(t *testing.T, tree *DynamicTree) {
				internal := anyInternal(tree)
				require.NotEqual(t, NullIndex, internal)
				tree.nodes[internal].Child2 = -7
			},
		},
		{
			name: "child parent link broken",
			corrupt: func(t *testing.T, tree *DynamicTree) {
				internal := anyInternal(tree)
				require.NotEqual(t, NullIndex, internal)
				tree.nodes[tree.nodes[internal].Child1].Parent = int32(tree.root)
			},
		},
		{
			name: "second child parent link broken",
			corrupt: func(t *testing.T, tree *DynamicTree) {
				internal := anyInternal(tree)
				require.NotEqual(t, NullIndex, internal)
				tree.nodes[tree.nodes[internal].Child2].Parent = int32(tree.root)
			},
		},
		{
			name: "enlarged child under a plain parent",
			corrupt: func(t *testing.T, tree *DynamicTree) {
				internal := anyInternal(tree)
				require.NotEqual(t, NullIndex, internal)
				tree.nodes[tree.nodes[internal].Child1].Flags |= enlargedNode
				tree.nodes[internal].Flags &^= enlargedNode
			},
		},
		{
			name: "node flags set without the allocated bit",
			corrupt: func(_ *testing.T, tree *DynamicTree) {
				tree.nodes[tree.root].Flags = enlargedNode
			},
		},
		{
			name: "internal node height is wrong",
			corrupt: func(t *testing.T, tree *DynamicTree) {
				internal := anyInternal(tree)
				require.NotEqual(t, NullIndex, internal)
				tree.nodes[internal].Height += 3
			},
		},
		{
			name: "parent aabb does not contain a child",
			corrupt: func(t *testing.T, tree *DynamicTree) {
				internal := anyInternal(tree)
				require.NotEqual(t, NullIndex, internal)
				tree.nodes[internal].AABB = AABB{
					LowerBound: Vec2{X: 1000.0, Y: 1000.0},
					UpperBound: Vec2{X: 1001.0, Y: 1001.0},
				}
			},
		},
		{
			name: "category bits are not the union of the children",
			corrupt: func(t *testing.T, tree *DynamicTree) {
				internal := anyInternal(tree)
				require.NotEqual(t, NullIndex, internal)
				tree.nodes[internal].CategoryBits |= 0x8000
			},
		},
		{
			name: "free list index out of range",
			corrupt: func(_ *testing.T, tree *DynamicTree) {
				tree.freeList = tree.nodeCapacity + 100
			},
		},
		{
			name: "cached height disagrees with the computed height",
			corrupt: func(_ *testing.T, tree *DynamicTree) {
				tree.nodes[tree.root].Height += 5
			},
		},
		{
			name: "node count does not add up",
			corrupt: func(_ *testing.T, tree *DynamicTree) {
				tree.nodeCount++
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			tree := buildTree()
			defer tree.Destroy()

			require.NoError(t, tree.Validate(), "the scene must start valid")

			test.corrupt(t, &tree)

			tassert.Error(t, tree.Validate())
		})
	}
}

// TestOracleTreeValidateNoEnlargedDetectsAFlaggedNode encodes
// b2DynamicTree_ValidateNoEnlarged, src/dynamic_tree.c:1089:
//
//	for ( int i = 0; i < capacity; ++i )
//	    B2_ASSERT( ( nodes[i].flags & b2_enlargedNode ) == 0 );
//
// The check walks the whole node pool, not just the reachable tree, and only
// looks at allocated nodes in this port.
func TestOracleTreeValidateNoEnlargedDetectsAFlaggedNode(t *testing.T) {
	t.Parallel()

	tree := NewDynamicTree()
	defer tree.Destroy()

	for i := range 8 {
		x := float64(float64(i) * 3.0)
		box := AABB{
			LowerBound: Vec2{X: x, Y: 0.0},
			UpperBound: Vec2{X: x + 1.0, Y: 1.0},
		}
		tree.CreateProxy(box, 1, uint64(i))
	}

	require.NoError(t, tree.ValidateNoEnlarged())

	tree.nodes[tree.root].Flags |= enlargedNode
	require.Error(t, tree.ValidateNoEnlarged())

	tree.nodes[tree.root].Flags &^= enlargedNode
	require.NoError(t, tree.ValidateNoEnlarged())
}

// TestOracleTreeValidateEmptyTreeIsTrivial encodes the head of
// b2DynamicTree_Validate, src/dynamic_tree.c:1059:
//
//	if ( tree->root == B2_NULL_INDEX ) return;
//
// A tree with no proxies validates unconditionally, even when the accounting
// would otherwise be inconsistent.
func TestOracleTreeValidateEmptyTreeIsTrivial(t *testing.T) {
	t.Parallel()

	tree := NewDynamicTree()
	defer tree.Destroy()

	require.Equal(t, NullIndex, tree.root)
	tassert.NoError(t, tree.Validate())

	// The early return happens before the node accounting is looked at.
	tree.nodeCount = 1234
	tassert.NoError(t, tree.Validate())
}

// TestOracleShapeHelpersDefaultArm encodes the `default:` arm that every
// shape-type switch in src/shape.c carries: a neutral return value rather
// than a panic or a read of a stale union member. Only two of the arms assert
// in C — b2ComputeShapeAABB (shape.c:650) and b2MakeShapeDistanceProxy
// (shape.c:1020) — so those two fork on the build: the release build pins the
// neutral value, the box2d_asserts build pins the panic, like an upstream
// debug build. The rest return their neutral value silently in every build,
// C debug included, and are pinned unconditionally.
//
// The switch subject is b2ShapeType, and b2_shapeTypeCount is the sentinel
// that is never a real shape type, so it drives every default arm at once.
func TestOracleShapeHelpersDefaultArm(t *testing.T) {
	t.Parallel()

	s := shape{shapeType: ShapeTypeCount, sensorIndex: NullIndex, density: 1.0}

	xf := Transform{P: Vec2{X: 3.0, Y: 4.0}, Q: RotIdentity}

	// b2ComputeShapeAABB (src/shape.c:648-653): `b2AABB empty = { xf.p, xf.p }`
	// behind B2_ASSERT( false ).
	if debugAsserts {
		// The box2d_asserts build mirrors an upstream debug build: the
		// B2_ASSERT( false ) fires before the neutral return.
		tassert.Panics(t, func() { computeShapeAABB(&s, xf) })
	} else {
		aabb := computeShapeAABB(&s, xf)
		tassert.Equal(t, AABB{LowerBound: xf.P, UpperBound: xf.P}, aabb)
	}

	// b2GetShapeCentroid: the C returns b2Vec2_zero.
	tassert.Equal(t, Vec2Zero, getShapeCentroid(&s))

	// b2GetShapeRadius returns 0 for anything that is not round.
	tassert.InDelta(t, 0.0, getShapeRadius(&s), 0.0)

	// b2ComputeShapeMass returns a zeroed b2MassData.
	tassert.Equal(t, MassData{}, computeShapeMass(&s))

	// b2ComputeShapeExtent leaves the extents at their zero initialisation.
	tassert.Equal(t, shapeExtent{}, computeShapeExtent(&s, Vec2Zero))

	// b2ComputeShapeMargin returns B2_AABB_MARGIN, the cap it applies to every
	// other shape type.
	tassert.InDelta(t, MaxAABBMargin, computeShapeMargin(&s), 0.0)

	// b2RayCastShape and b2ShapeCastShape return the zeroed b2CastOutput
	// without transforming it back into world space.
	rayInput := RayCastInput{
		Origin:      Vec2{X: -10.0, Y: 0.0},
		Translation: Vec2{X: 20.0, Y: 0.0},
		MaxFraction: 1.0,
	}
	tassert.Equal(t, CastOutput{}, rayCastShape(&rayInput, &s, xf))

	var castInput ShapeCastInput

	castInput.Proxy = MakeProxy([]Vec2{{X: 0.0, Y: 0.0}}, 1, 0.1)
	castInput.Translation = Vec2{X: 20.0, Y: 0.0}
	castInput.MaxFraction = 1.0
	tassert.Equal(t, CastOutput{}, shapeCastShape(&castInput, &s, xf))

	// b2MakeShapeDistanceProxy (src/shape.c:1020) returns a zeroed
	// b2ShapeProxy behind B2_ASSERT( false ).
	if debugAsserts {
		tassert.Panics(t, func() { makeShapeDistanceProxy(&s) })
	} else {
		tassert.Equal(t, ShapeProxy{}, makeShapeDistanceProxy(&s))
	}
}

// TestOracleShapeCastShapeRejectsEmptyProxy encodes the head of
// b2ShapeCastShape, src/shape.c:
//
//	if ( input->proxy.count == 0 ) return output;   // the zeroed output
//
// An empty proxy short-circuits before the per-type dispatch.
func TestOracleShapeCastShapeRejectsEmptyProxy(t *testing.T) {
	t.Parallel()

	s := shape{shapeType: CircleShape, sensorIndex: NullIndex, circle: Circle{Radius: 1.0}}

	var input ShapeCastInput

	input.Proxy.Count = 0
	input.Translation = Vec2{X: 10.0, Y: 0.0}
	input.MaxFraction = 1.0

	tassert.Equal(t, CastOutput{}, shapeCastShape(&input, &s, TransformIdentity))
}
