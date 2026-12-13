package world_test

import (
	"fmt"

	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/game"
	"github.com/argus-labs/world-engine/pkg/world"
)

func ExampleNew() {
	w, err := world.New(game.Definition())
	if err != nil {
		panic(err)
	}

	result, err := w.Tick()
	if err != nil {
		panic(err)
	}

	fmt.Println(result.Tick)
	// Output: 1
}
