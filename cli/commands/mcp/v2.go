package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"connectrpc.com/connect"
	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/shardv2"
	"github.com/argus-labs/world-engine/cli/pkg/local"
)

// -------------------------------------------------------------------------------------------------
// Shards built on the new runtime (pkg/cardinal)
//
// Each shard tool has two paths: the first Cardinal's, which the rest of this package is, and
// the one in this file for a shard on the new runtime. A call takes this one when the shard,
// asked once, describes itself as such a shard, or when the caller forces it.
// -------------------------------------------------------------------------------------------------

// protocolV2 is what a tool's output names the path of this file.
const protocolV2 = "v2"

// v2Shard is the shard of a tool call that takes the v2 path.
type v2Shard struct {
	client *shardv2.Client
	// desc is the shard's own description, which found it to be a v2 shard.
	desc   *shardv2.Description
	target shardTarget
}

// dialV2 returns the shard of a tool call as a v2 shard, and nil when the call is to take the
// first Cardinal's path, which then reports whatever is wrong with the call itself.
//
// A v2 shard serves its debug service on its management listener, never on the address players
// reach. A call names it in management_url for a shard outside the running world, and nothing
// else is looked up; shard_url is then the shard's session address, which only send_command
// needs. A call that names neither is to an instance of the running world (dialWorld). A call
// that names only shard_url takes the v1 path, unless the caller forced v2.
func (w *worlds) dialV2(ctx context.Context, args debugTargetArgs, protocol string) (*v2Shard, error) {
	want, err := debug.ParseProtocol(protocol)
	if err != nil {
		return nil, err
	}

	if want == debug.ProtocolV1 {
		return nil, nil //nolint:nilnil // no v2 shard and no error: the v1 path
	}

	shardID, err := requireShardID(args.shardID)
	if err != nil {
		return nil, err
	}

	if args.managementURL == "" && args.shardURL == "" {
		return w.dialWorld(ctx, shardID, args, want)
	}

	if args.managementURL == "" {
		if want == debug.ProtocolV2 {
			return nil, eris.Errorf("shard %q: a shard on the new runtime serves its debug service on its "+
				"management listener, not on shard_url: pass management_url (http:// and the management_address "+
				"the shard logs; http://127.0.0.1:5001 by default)", shardID)
		}

		return nil, nil //nolint:nilnil // no management listener named: the v1 path
	}

	target := shardTarget{instanceName: strings.TrimSpace(args.instanceName), shardURL: args.shardURL}
	if target.instanceName == "" {
		target.instanceName = shardID
	}

	at, err := managementAt(args.managementURL)
	if err != nil {
		return nil, err
	}

	client := w.shards.client(target.shardURL, at)

	desc, err := client.Describe(ctx)
	if err != nil {
		return nil, eris.Wrapf(err, "shard %q did not answer at management_url %s as a shard on the new runtime "+
			"(it serves its debug service there only with CARDINAL_DEBUG=true)", shardID, at.URL)
	}

	return &v2Shard{client: client, desc: desc, target: target}, nil
}

// dialWorld returns the instance of the running world a tool call names as a v2 shard: at the
// management listener its container publishes, with the token the container keeps, and with its
// address through the edge as its session address. It returns nil, for the first Cardinal's path,
// when the instance's container publishes no management listener or the shard does not answer
// there as a shard on the new runtime, unless the caller forced v2.
func (w *worlds) dialWorld(
	ctx context.Context, shardID string, args debugTargetArgs, want debug.Protocol,
) (*v2Shard, error) {
	refuse := func(err error) (*v2Shard, error) {
		if want == debug.ProtocolV2 {
			return nil, err
		}

		return nil, nil //nolint:nilnil // no v2 shard and no error: the v1 path reports what is wrong
	}

	project, err := w.resolveShardWorld(ctx, shardID, args.project)
	if err != nil {
		return refuse(err)
	}

	instance, err := w.resolveInstanceName(ctx, project, shardID, args.instanceName)
	if err != nil {
		return refuse(err)
	}

	at, err := w.shardManagement(ctx, project, instance)
	if err != nil {
		return refuse(eris.Wrapf(err, "shard %q: a shard on the new runtime serves its debug service on its "+
			"management listener; restart the world with this CLI, or pass management_url", shardID))
	}

	target := shardTarget{instanceName: instance, shardURL: local.ShardAPIURL(project, instance)}
	client := w.shards.client(target.shardURL, at)

	desc, err := client.Describe(ctx)
	if err != nil {
		return refuse(eris.Wrapf(err, "shard %q did not answer at its management listener %s as a shard on the "+
			"new runtime (it serves its debug service there only with CARDINAL_DEBUG=true)", shardID, at.URL))
	}

	return &v2Shard{client: client, desc: desc, target: target}, nil
}

// shardManagement reads an instance's management listener and token from its container, or
// from w.management when a test sets it.
func (w *worlds) shardManagement(ctx context.Context, project, instance string) (shardv2.Management, error) {
	if w.management != nil {
		return w.management(ctx, project, instance)
	}

	rt, done, err := w.reader(project)
	if err != nil {
		return shardv2.Management{}, err
	}
	defer done()

	return rt.ShardManagement(ctx, instance)
}

// v2Clients holds one client per shard: per session address, management listener and token. A
// client is one client instance of each identity it sends commands for, and the shard counts the
// commands of all its sessions of an identity in one sequence space only while the client
// remembers that space: a command that waits on a paused shard stays queued when the same player
// sends the next one.
type v2Clients struct {
	mu    sync.Mutex
	byKey map[v2ClientKey]*shardv2.Client // Guarded by mu.
}

// v2ClientKey is what tells two shards' clients apart: the addresses, and the token the client's
// debug service sends, which the environment can change between two calls.
type v2ClientKey struct {
	session    string
	management shardv2.Management
}

// client returns the client of the shard whose session service is at url and whose management
// listener is at.
func (c *v2Clients) client(url string, at shardv2.Management) *shardv2.Client {
	c.mu.Lock()
	defer c.mu.Unlock()

	at.URL = strings.TrimRight(at.URL, "/")
	key := v2ClientKey{session: strings.TrimRight(url, "/"), management: at}

	if client, ok := c.byKey[key]; ok {
		return client
	}

	if c.byKey == nil {
		c.byKey = map[v2ClientKey]*shardv2.Client{}
	}

	client := shardv2.New(key.session, at)
	c.byKey[key] = client

	return client
}

// managementAt returns how a tool reaches a v2 shard's management listener: the URL the caller
// named, with the operator's token from the CLI's environment (CARDINAL_MANAGEMENT_TOKEN). As
// with WORLD_ARGUS_TOKEN, the token is a credential and the URL is the caller's: the token goes
// to a listener on this machine only, and a call that would send it elsewhere is refused rather
// than sent without it.
func managementAt(url string) (shardv2.Management, error) {
	token := strings.TrimSpace(os.Getenv(shardv2.TokenEnv))
	if token != "" && !isLocalShardURL(url) {
		return shardv2.Management{}, eris.Errorf(
			"refusing to send %s to %q: the token is only sent to shards on this machine", shardv2.TokenEnv, url)
	}

	return shardv2.Management{URL: url, Token: token}, nil
}

// -------------------------------------------------------------------------------------------------
// introspect
// -------------------------------------------------------------------------------------------------

// SystemInfo is one system of a v2 shard's schedule.
type SystemInfo struct {
	Name     string   `json:"name"`
	Stage    string   `json:"stage,omitempty"`
	Reads    []string `json:"reads,omitempty"`
	Writes   []string `json:"writes,omitempty"`
	Commands []string `json:"commands,omitempty"`
	Emits    []string `json:"emits,omitempty"`
}

// introspectV2 describes a v2 shard: its registered types, each with the JSON Schema of the JSON
// that send_command takes for it and get_state shows, and its schedule.
func introspectV2(shard *v2Shard) (IntrospectOutput, error) {
	out := IntrospectOutput{
		Protocol: protocolV2,
		TickRate: shard.desc.GetTickRate(),
		Stages:   shard.desc.GetStages(),
	}

	for _, typ := range shard.desc.GetTypes() {
		var list *[]NamedSchema

		switch wire.Kind(typ.GetKind()) {
		case wire.KindCommand:
			list = &out.Commands
		case wire.KindComponent:
			list = &out.Components
		case wire.KindEvent:
			list = &out.Events
		case wire.KindSingleton:
			list = &out.Singletons
		case wire.KindQueue, wire.KindOutbox, wire.KindSignal, wire.KindStruct:
			// State and inputs that no tool sends or filters on: get_state shows their values.
			// A signal that never leaves a tick is not in the lock at all.
			continue
		default:
			continue
		}

		schema, err := shard.desc.Schema.JSONSchema(typ.GetName())
		if err != nil {
			return IntrospectOutput{}, eris.Wrapf(err, "failed to describe %s", typ.GetName())
		}

		*list = append(*list, NamedSchema{Name: typ.GetName(), Schema: schema, Durable: typ.GetDurable()})
	}

	for _, sys := range shard.desc.GetSystems() {
		out.Systems = append(out.Systems, SystemInfo{
			Name: sys.GetName(), Stage: sys.GetStage(), Reads: sys.GetReads(), Writes: sys.GetWrites(),
			Commands: sys.GetCommands(), Emits: sys.GetEmits(),
		})
	}

	// By name, whatever order the shard lists its types in, and never null, as on the v1 path.
	out.Commands = byName(out.Commands)
	out.Components = byName(out.Components)
	out.Events = byName(out.Events)

	if out.Singletons != nil {
		out.Singletons = byName(out.Singletons)
	}

	return out, nil
}

// byName sorts schemas by name. A nil list becomes an empty one.
func byName(list []NamedSchema) []NamedSchema {
	if list == nil {
		return []NamedSchema{}
	}

	slices.SortFunc(list, func(a, b NamedSchema) int { return strings.Compare(a.Name, b.Name) })

	return list
}

// -------------------------------------------------------------------------------------------------
// get_state
// -------------------------------------------------------------------------------------------------

// QueueState is one queue of a v2 shard.
type QueueState struct {
	Name  string `json:"name"`
	Count int    `json:"count" jsonschema_description:"Items in the queue; items holds at most max_entities of them"`
	Items []any  `json:"items" jsonschema_description:"The items, the next to be drained first"`
}

// OutboxState is one outbox of a v2 shard.
type OutboxState struct {
	Name     string          `json:"name"`
	Count    int             `json:"count"    jsonschema_description:"Messages posted and not yet acknowledged; messages holds at most max_entities of them"`
	Messages []OutboxMessage `json:"messages" jsonschema_description:"The messages, oldest first"`
}

// OutboxMessage is one message a v2 shard posted to another shard.
type OutboxMessage struct {
	Tick  uint64 `json:"tick"`
	Seq   uint32 `json:"seq"`
	To    string `json:"to"`
	Value any    `json:"value"`
}

// getStateV2 reads a v2 shard's state and shows it in the debug service's own rendering: each
// value is the JSON the service wrote for it. The where clause is evaluated on the same values
// decoded from their wire payloads through the shard's lock, so that numbers compare as numbers
// whatever their width.
func getStateV2(ctx context.Context, shard *v2Shard, args GetStateInput, filter stateFilter) (GetStateOutput, error) {
	res, err := shard.client.Debug.GetState(ctx, connect.NewRequest(&cardinalv2.GetStateRequest{}))
	if err != nil {
		return GetStateOutput{}, eris.Wrapf(err, "failed to read state from shard %q", args.ShardID)
	}

	limit := args.MaxEntities
	if limit == 0 {
		limit = defaultMaxStateEntities
	}

	state := res.Msg

	result, err := flattenV2State(state, shard.desc.Schema, limit, filter, args.Where)
	if err != nil {
		return GetStateOutput{}, eris.Wrap(err, "failed to flatten world state")
	}

	out := GetStateOutput{
		ShardID:      args.ShardID,
		InstanceName: shard.target.instanceName,
		IsPaused:     state.GetIsPaused(),
		TickHeight:   state.GetTickHeight(),
		EntityCount:  result.total,
		Matched:      result.matched,
		Truncated:    len(result.entities) < result.matched,
		Entities:     result.entities,
		Protocol:     protocolV2,
		Digest:       fmt.Sprintf("%016x", state.GetDigest()),
	}

	if len(state.GetSingletons()) > 0 {
		out.Singletons = make(map[string]any, len(state.GetSingletons()))
		for _, singleton := range state.GetSingletons() {
			out.Singletons[singleton.GetName()] = json.RawMessage(singleton.GetJson())
		}
	}

	for _, queue := range state.GetQueues() {
		shown := QueueState{Name: queue.GetName(), Count: len(queue.GetItems()), Items: []any{}}
		for _, item := range capped(queue.GetItems(), limit) {
			shown.Items = append(shown.Items, json.RawMessage(item.GetJson()))
		}

		out.Queues = append(out.Queues, shown)
	}

	for _, outbox := range state.GetOutboxes() {
		shown := OutboxState{Name: outbox.GetName(), Count: len(outbox.GetMessages()), Messages: []OutboxMessage{}}
		for _, msg := range capped(outbox.GetMessages(), limit) {
			shown.Messages = append(shown.Messages, OutboxMessage{
				Tick: msg.GetTick(), Seq: msg.GetSeq(), To: msg.GetTo(), Value: json.RawMessage(msg.GetJson()),
			})
		}

		out.Outboxes = append(out.Outboxes, shown)
	}

	return out, nil
}

// capped returns at most limit items. A negative limit keeps them all.
func capped[T any](items []T, limit int) []T {
	if limit < 0 || len(items) <= limit {
		return items
	}

	return items[:limit]
}

// v2Entity is one entity of a v2 shard's state with its rows, gathered from the tables.
type v2Entity struct {
	id     uint64
	owner  string
	parent uint64
	// names are the wire names of the entity's components, in schema order, with each one's
	// row beside it.
	names []string
	rows  []*cardinalv2.DebugRow
}

// gatherV2Entities turns the state's tables, which hold one row per entity that has the
// component, into the entities with their components. Entities come in ascending index order.
func gatherV2Entities(state *cardinalv2.GetStateResponse) []*v2Entity {
	entities := make([]*v2Entity, 0, len(state.GetEntities()))
	byID := make(map[uint64]*v2Entity, len(state.GetEntities()))

	for _, e := range state.GetEntities() {
		entity := &v2Entity{id: e.GetId(), owner: e.GetOwner(), parent: e.GetParent()}
		entities = append(entities, entity)
		byID[entity.id] = entity
	}

	for _, table := range state.GetTables() {
		for _, row := range table.GetRows() {
			entity, known := byID[row.GetEntity()]
			if !known {
				// The service lists every live entity, so this is a row of none of them; it is
				// shown all the same.
				entity = &v2Entity{id: row.GetEntity()}
				entities = append(entities, entity)
				byID[entity.id] = entity
			}

			entity.names = append(entity.names, table.GetName())
			entity.rows = append(entity.rows, row)
		}
	}

	return entities
}

// flattenV2State is flattenWorldState for a v2 shard's state: the entities the filter accepts,
// at most limit of them, each with its components keyed by wire name.
func flattenV2State(
	state *cardinalv2.GetStateResponse, schema *shardv2.Schema, limit int, filter stateFilter, where string,
) (flattenResult, error) {
	entities := gatherV2Entities(state)
	result := flattenResult{entities: make([]EntityState, 0), total: len(entities)}

	// The modules whose components the state holds: each is a variable of the where clause on
	// every entity, so that 'game.Health == nil' reads as written on an entity with no component
	// of the module at all.
	var (
		modules []string
		reads   []string
	)

	if filter.where != nil {
		for _, table := range state.GetTables() {
			if module, _ := wire.SplitName(table.GetName()); !slices.Contains(modules, module) {
				modules = append(modules, module)
			}
		}

		reads = v2WhereReads(where)
	}

	for _, entity := range entities {
		if !filter.matchesComponents(entity.names) {
			continue
		}

		atLimit := limit >= 0 && len(result.entities) >= limit

		// Past the limit with no where clause the entity only moves the count.
		if atLimit && filter.where == nil {
			result.matched++

			continue
		}

		if filter.where != nil {
			ok, err := matchesV2Where(filter, schema, entity, modules, reads)
			if err != nil {
				return flattenResult{}, err
			}

			if !ok {
				continue
			}
		}

		result.matched++

		if atLimit {
			continue
		}

		result.entities = append(result.entities, entity.shown())
	}

	return result, nil
}

// shown returns the entity as get_state returns it: every component in the service's rendering.
func (e *v2Entity) shown() EntityState {
	components := make(map[string]any, len(e.names))
	for i, name := range e.names {
		components[name] = json.RawMessage(e.rows[i].GetJson())
	}

	shown := EntityState{ID: strconv.FormatUint(e.id, 10), Components: components, Owner: e.owner}
	if e.parent != 0 {
		shown.Parent = strconv.FormatUint(e.parent, 10)
	}

	return shown
}

// matchesV2Where evaluates the where clause on one entity. The variables are the module names,
// each an object of the entity's components of that module ('game.Health.HP'), plus '_id' and
// '_owner'.
func matchesV2Where(
	filter stateFilter, schema *shardv2.Schema, entity *v2Entity, modules, reads []string,
) (bool, error) {
	env := make(map[string]any, len(modules)+2) //nolint:mnd // the modules, _id and _owner
	env["_id"] = strconv.FormatUint(entity.id, 10)
	env["_owner"] = entity.owner

	byModule := make(map[string]map[string]any, len(modules))
	for _, module := range modules {
		byModule[module] = map[string]any{}
		env[module] = byModule[module]
	}

	for i, name := range entity.names {
		value, err := schema.Decode(name, entity.rows[i].GetPayload())
		if err != nil {
			return false, eris.Wrapf(err, "failed to decode a %s of entity %d", name, entity.id)
		}

		module, typ := wire.SplitName(name)
		byModule[module][typ] = value
	}

	output, err := expr.Run(filter.where, env)
	if err != nil {
		// As on the v1 path: a failure while the entity lacks a component the clause reads a
		// field of is a non-match, whichever operation failed.
		for _, name := range reads {
			if !slices.Contains(entity.names, name) {
				return false, nil
			}
		}

		return false, eris.Wrap(err, "failed to run where clause")
	}

	matched, ok := output.(bool)
	if !ok {
		return false, eris.New("where clause must evaluate to a boolean")
	}

	return matched, nil
}

// v2WhereReads returns the components a where clause reads fields of: for 'game.Health.HP > 5'
// it is "game.Health". A component that is only compared whole ('game.Health == nil') is not
// one, as on the v1 path.
func v2WhereReads(where string) []string {
	tree, err := parser.Parse(where)
	if err != nil {
		return nil
	}

	v := &v2ReadVisitor{names: map[string]struct{}{}}
	ast.Walk(&tree.Node, v)

	return slices.Sorted(maps.Keys(v.names))
}

type v2ReadVisitor struct {
	names map[string]struct{}
}

// Visit collects "<module>.<Type>" from every member access on it: the node 'game.Health.HP' is
// a member access whose object is the member access 'game.Health'.
func (v *v2ReadVisitor) Visit(node *ast.Node) {
	member, ok := (*node).(*ast.MemberNode)
	if !ok {
		return
	}

	component, ok := member.Node.(*ast.MemberNode)
	if !ok {
		return
	}

	module, isIdent := component.Node.(*ast.IdentifierNode)
	typ, isName := component.Property.(*ast.StringNode)

	if isIdent && isName {
		v.names[module.Value+"."+typ.Value] = struct{}{}
	}
}

// -------------------------------------------------------------------------------------------------
// send_command
// -------------------------------------------------------------------------------------------------

// sendCommandV2 encodes a command from JSON through the shard's wire schema, sends it on a
// session of the caller's identity, and returns the shard's reply.
func sendCommandV2(ctx context.Context, shard *v2Shard, args SendCommandInput) (SendCommandOutput, error) {
	url := shard.target.shardURL
	if url == "" {
		return SendCommandOutput{}, eris.New("send_command on a shard on the new runtime needs shard_url, " +
			"the address players reach, beside management_url")
	}

	// As on the v1 path: the token is a real credential and goes to this machine only.
	if os.Getenv(argusTokenEnv) != "" && !isLocalShardURL(url) {
		return SendCommandOutput{}, eris.Errorf(
			"refusing to send %s to %q: the token is only used for worlds on this machine", argusTokenEnv, url)
	}

	name, reply, err := shard.client.SendCommand(ctx, shard.desc, args.PlayerID, args.CommandName,
		[]byte(args.Payload), connect.WithInterceptors(&devAuthInterceptor{playerID: args.PlayerID, target: url}))
	if err != nil {
		return SendCommandOutput{}, eris.Wrapf(authHint(err), "failed to send command %q to shard instance %q",
			args.CommandName, shard.target.instanceName)
	}

	out := SendCommandOutput{
		ShardID:      args.ShardID,
		InstanceName: shard.target.instanceName,
		CommandName:  name,
		Protocol:     protocolV2,
		TickHeight:   reply.Tick,
	}

	switch {
	case reply.Queued:
		out.Reply = "queued"
		out.Message = fmt.Sprintf("The shard is paused at tick %d: %s is queued and runs in its next tick "+
			"(debug_control step or resume)", reply.Tick, name)
	case reply.OK():
		out.Reply = reply.CodeName()
		out.Message = fmt.Sprintf("%s ran in tick %d", name, reply.Tick)
	default:
		out.Reply, out.ReplyMessage = reply.CodeName(), reply.Message
		out.Message = fmt.Sprintf(
			"%s was answered %q in tick %d: %s",
			name,
			reply.CodeName(),
			reply.Tick,
			reply.Message,
		)
	}

	return out, nil
}
