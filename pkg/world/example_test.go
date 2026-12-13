package world_test

import (
	"fmt"

	"github.com/argus-labs/world-engine/pkg/world"
)

func ExampleNew() {
	w := world.New(world.Module("game"))

	result, err := w.Tick()
	if err != nil {
		panic(err)
	}

	fmt.Println(result.Tick)
	// Output: 1
}
