package multishard_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	otherworld "github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/other_world"
	chatcommand "github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/command"
	chatcomponent "github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/component"
	chatevent "github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/event"
	chatsystem "github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/system"
	gamecommand "github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/command"
	gamecomponent "github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/component"
	gameevent "github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/event"
	gamesystem "github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/system"
)

func TestDSTGame(t *testing.T) {
	cardinal.RunDST(t, func(w *cardinal.World) {
		tags := w.RegisterComponent[gamecomponent.PlayerTag]()
		positions := w.RegisterComponent[gamecomponent.Position]()
		online := w.RegisterComponent[gamecomponent.OnlineStatus]()

		spawnCmd := w.RegisterCommand[gamecommand.PlayerSpawn]()
		moveCmd := w.RegisterCommand[gamecommand.MovePlayer]()
		leaveCmd := w.RegisterCommand[gamecommand.PlayerLeave]()

		spawnEvent := w.RegisterEvent[gameevent.PlayerSpawn]()
		moveEvent := w.RegisterEvent[gameevent.PlayerMovement]()
		departureEvent := w.RegisterEvent[gameevent.PlayerDeparture]()

		players := cardinal.Query3(tags, positions, online)

		w.RegisterSystem(&gamesystem.PlayerSpawnSystem{
			ChatWorld:   otherworld.Chat(),
			Tags:        tags,
			Positions:   positions,
			Online:      online,
			Commands:    spawnCmd,
			PlayerSpawn: spawnEvent,
		})
		w.RegisterSystem(&gamesystem.MovePlayerSystem{
			Players:        players,
			Commands:       moveCmd,
			PlayerSpawn:    spawnEvent,
			PlayerMovement: moveEvent,
		})
		w.RegisterSystem(&gamesystem.PlayerLeaveSystem{
			Players:         players,
			Commands:        leaveCmd,
			PlayerDeparture: departureEvent,
		})
		w.RegisterSystem(&gamesystem.OnlineStatusUpdater{
			Players:         cardinal.Query2(online, tags),
			PlayerDeparture: departureEvent,
		})
	}, nil)
}

func TestDSTChat(t *testing.T) {
	cardinal.RunDST(t, func(w *cardinal.World) {
		userTags := w.RegisterComponent[chatcomponent.UserTag]()
		chats := w.RegisterComponent[chatcomponent.Chat]()
		userChatCmd := w.RegisterCommand[chatcommand.UserChat]()
		userChatEvent := w.RegisterEvent[chatevent.UserChat]()

		w.RegisterSystem(&chatsystem.UserChatSystem{
			UserTags:  userTags,
			Chats:     chats,
			Commands:  userChatCmd,
			UserChats: userChatEvent,
		})
	}, nil)
}
