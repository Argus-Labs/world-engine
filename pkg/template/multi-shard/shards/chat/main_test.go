package main_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/command"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/component"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/event"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/system"
	"github.com/stretchr/testify/require"
)

func TestDST(t *testing.T) {
	cardinal.RunDST(t, func(w *cardinal.World) {
		registerSystems(w)
	}, nil)
}

func TestE2E(t *testing.T) {
	cardinal.RunE2E(t, func() *cardinal.World {
		debug := false

		// Keep world setup aligned with shards/chat/main.go.
		w, err := cardinal.NewWorld(cardinal.WorldOptions{
			Project:             "project",
			ShardID:             "chat",
			TickRate:            20,
			SnapshotRate:        50,
			SnapshotStorageType: snapshot.StorageTypeJetStream,
			Debug:               &debug,
		})
		require.NoError(t, err)

		registerSystems(w)

		return w
	})
}

func registerSystems(w *cardinal.World) {
	userTags := w.RegisterComponent[component.UserTag]()
	chats := w.RegisterComponent[component.Chat]()

	userChatCmd := w.RegisterCommand[command.UserChat]()

	userChatEvent := w.RegisterEvent[event.UserChat]()

	w.RegisterSystem(&system.UserChatSystem{
		UserTags:  userTags,
		Chats:     chats,
		Commands:  userChatCmd,
		UserChats: userChatEvent,
	})
}
