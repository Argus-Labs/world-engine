package ecs

// Create creates a new entity with no components and returns its generational EntityID.
func (w *World) Create() EntityID {
	return w.state.newEntity()
}

// Destroy deletes an entity and all of its components from the world.
// Returns true if the entity was alive and destroyed, false otherwise.
func (w *World) Destroy(eid EntityID) bool {
	return w.state.removeEntity(eid)
}

// Alive reports whether eid currently refers to a live entity in this world.
// An ID kept after its entity was destroyed is not alive, even once a new entity reuses its index.
func (w *World) Alive(eid EntityID) bool {
	return w.state.alive(eid)
}
