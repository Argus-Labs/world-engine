package world_test

import (
	"fmt"

	"github.com/argus-labs/world-engine/pkg/world"
)

func ExampleNew() {
	w, err := world.New(world.Options{TickRate: 30}, world.Module("game"))
	if err != nil {
		panic(err)
	}

	result, err := w.Tick(world.TickInput{})
	if err != nil {
		panic(err)
	}

	fmt.Println(result.Tick)
	// Output: 1
}
