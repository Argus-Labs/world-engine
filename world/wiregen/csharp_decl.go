package wiregen

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/world/wire"
)

// structDecl writes the struct that holds one type.
func (g *csGen) structDecl(w *csWriter, ct *csType) {
	what := fmt.Sprintf("The %s %s.", ct.t.Kind, ct.t.Name)
	if ct.t.Kind.Registered() {
		what = fmt.Sprintf("The %s %s, type ID %d.", ct.t.Kind, ct.t.Name, ct.t.ID)
	}

	w.lines("", "/// <summary>"+what+"</summary>", "public readonly struct "+ct.name, "{")

	if len(ct.fields) == 0 {
		w.line("}")
		return
	}

	params := make([]string, 0, len(ct.fields))
	backed := false

	for _, f := range ct.fields {
		params = append(params, g.typeOf(f.f.Type)+" "+f.param)

		if backing := g.backing(f); backing != "" {
			w.line(backing)

			backed = true
		}
	}

	if backed {
		w.line("")
	}

	w.lines("public "+ct.name+"("+strings.Join(params, ", ")+")", "{")

	for _, f := range ct.fields {
		if g.backing(f) != "" {
			w.line("_" + strings.TrimPrefix(f.param, "@") + " = " + f.param + ";")
		} else {
			w.line(f.prop + " = " + f.param + ";")
		}
	}

	w.line("}")

	for _, f := range ct.fields {
		w.lines("", g.property(f))
	}

	w.line("}")
}

// backing returns the declaration of the field behind a property whose zero value is not the
// default value of its C# type: a string, which is never null, and an array, which always has
// all its elements. It returns "" for any other field.
func (g *csGen) backing(f csField) string {
	r := f.f.Type
	name := "_" + strings.TrimPrefix(f.param, "@")

	switch {
	case r.Kind == wire.RefString:
		return "private readonly string? " + name + ";"
	case r.Kind == wire.RefArray, fixedBytes(r):
		return "private readonly " + g.typeOf(r) + " " + name + ";"
	}

	return ""
}

// property returns the declaration of the property that holds a field.
func (g *csGen) property(f csField) string {
	r := f.f.Type
	name := "_" + strings.TrimPrefix(f.param, "@")
	head := "public " + g.typeOf(r) + " " + f.prop

	switch {
	case r.Kind == wire.RefString:
		return head + " => " + name + ` ?? "";`
	case r.Kind == wire.RefArray, fixedBytes(r):
		return head + " => " + name + ".Count == 0 ? " + g.zeroField(r) + " : " + name + ";"
	}

	return head + " { get; }"
}

// apiClass writes the API class of one module: a method for each command and an event for each
// event.
func (g *csGen) apiClass(w *csWriter, mod *csModule) {
	session := csRuntime + "ShardSession"

	w.lines(
		"",
		"/// <summary>The commands and events of the module "+mod.name+".</summary>",
		"public sealed class "+mod.api,
		"{",
		"private readonly "+session+" _session;",
	)

	for i, ev := range mod.events {
		w.line(fmt.Sprintf("private readonly %sEventStream<%s> _event%d;", csRuntime, ev.name, i))
	}

	w.lines(
		"",
		"public "+mod.api+"("+session+" session)",
		"{",
		"_session = session ?? throw new "+csSystem+"ArgumentNullException(nameof(session));",
	)

	for i, ev := range mod.events {
		w.line(fmt.Sprintf("_event%d = session.Events(%s.%s);", i, g.schemaClass(), ev.name))
	}

	w.line("}")

	for _, cmd := range mod.commands {
		params := make([]string, 0, len(cmd.fields))
		args := make([]string, 0, len(cmd.fields))

		for _, f := range cmd.fields {
			params = append(params, g.typeOf(f.f.Type)+" "+f.param)
			args = append(args, f.param)
		}

		body := "default"
		if len(args) > 0 {
			body = "new " + cmd.name + "(" + strings.Join(args, ", ") + ")"
		}

		w.lines(
			"",
			"/// <summary>",
			"/// Sends the command "+cmd.t.Name+". The task completes when the shard's reply arrives, in the",
			"/// frame that carries the command's effects.",
			"/// </summary>",
			fmt.Sprintf("public %sThreading.Tasks.Task<%sResult> %s(%s)",
				csSystem, csRuntime, cmd.bare, strings.Join(params, ", ")),
			"{",
			fmt.Sprintf("return _session.Send<%s>(%s.%s, %s);", cmd.name, g.schemaClass(), cmd.name, body),
			"}",
		)
	}

	for i, ev := range mod.events {
		w.lines(
			"",
			"/// <summary>Raised for each event "+ev.t.Name+" this session receives.</summary>",
			fmt.Sprintf("public event %sAction<%s> %s", csSystem, ev.name, ev.bare),
			"{",
			fmt.Sprintf("add => _event%d.Subscribe(value);", i),
			fmt.Sprintf("remove => _event%d.Unsubscribe(value);", i),
			"}",
		)
	}

	w.line("}")
}

// shardDecl writes the class that holds a session and the API of every module.
func (g *csGen) shardDecl(w *csWriter) {
	session := csRuntime + "ShardSession"
	shard := g.shardClass()

	w.lines(
		"",
		"/// <summary>",
		"/// A session with a shard of this schema: its state, and the API of each of its modules.",
		"/// </summary>",
		"public sealed class "+shard+" : "+csRuntime+"IWorldShard",
		"{",
		"public static "+csRuntime+"WorldProject Project { get; } = new "+csRuntime+"WorldProject("+
			csString(g.project.GameID)+", "+csString(g.project.AuthURL)+");",
		"public string ShardId => "+csString(g.project.ShardID)+";",
		"string "+csRuntime+"IWorldShard.GameId => Project.GameId;",
		"",
		"public "+shard+"()",
		csIndent+": this(new "+session+"("+g.schemaClass()+".Schema))",
		"{",
		"}",
		"",
		"public "+shard+"("+session+" session)",
		"{",
		"Session = session ?? throw new "+csSystem+"ArgumentNullException(nameof(session));",
		"if (!"+csSystem+"Object.ReferenceEquals(session.Schema, "+g.schemaClass()+".Schema))",
		"{",
		"throw new "+csSystem+"ArgumentException(\"the session is of another schema\", nameof(session));",
		"}",
	)

	if len(g.modules) > 0 {
		w.line("")
	}

	for _, mod := range g.modules {
		w.line(mod.prop + " = new " + mod.api + "(session);")
	}

	w.lines(
		"}",
		"",
		"/// <summary>The session: its status, its transport and what it is waiting for.</summary>",
		"public "+session+" Session { get; }",
		"",
		"/// <summary>The state this session may see.</summary>",
		"public "+csRuntime+"StateMirror State => Session.State;",
	)

	for _, mod := range g.modules {
		w.lines(
			"",
			"/// <summary>The commands and events of the module "+mod.name+".</summary>",
			"public "+mod.api+" "+mod.prop+" { get; }",
		)
	}

	w.line("}")
}

// schemaDecl writes the class that holds the protocol epoch, the schema hash and the
// registration of every type by its type ID.
func (g *csGen) schemaDecl(w *csWriter) {
	hash := g.lock.Hash()

	literal := make([]string, 0, len(hash))
	for _, b := range hash {
		literal = append(literal, fmt.Sprintf("0x%02x", b))
	}

	w.lines(
		"",
		"/// <summary>",
		"/// The schema this file was generated from: what the client says in its hello, and every type",
		"/// a frame can name, by its type ID.",
		"/// </summary>",
		"public static class "+g.schemaClass(),
		"{",
		"/// <summary>The protocol epoch of the world.lock. A shard serves this client only at that epoch.</summary>",
		fmt.Sprintf("public const uint ProtocolEpoch = %d;", g.lock.Epoch),
		"",
		"/// <summary>The schema hash of the world.lock, in hex.</summary>",
		fmt.Sprintf("public const string SchemaHashHex = \"%x\";", hash),
		"",
		"/// <summary>The schema hash of the world.lock: opaque bytes, compared for equality only.</summary>",
		"public static "+csSystem+"ReadOnlySpan<byte> SchemaHash => new byte[]",
		"{",
	)

	const perLine = 8
	for chunk := range slices.Chunk(literal, perLine) {
		w.line(strings.Join(chunk, ", ") + ",")
	}

	w.line("};")

	registered := make([]string, 0, len(g.types))

	for _, ct := range g.types {
		var kind, extra string

		switch ct.t.Kind { //nolint:exhaustive // a struct is not registered, and queues and signals are left out
		case wire.KindComponent:
			kind = "TableType"
		case wire.KindSingleton:
			kind = "SingletonType"
		case wire.KindEvent:
			kind = "EventType"
		case wire.KindCommand:
			kind, extra = "CommandType", g.wireClass()+".Write"+g.codecName(ct.t.Name)+", "
		default:
			continue
		}

		typ := csRuntime + kind + "<" + ct.name + ">"
		codec := g.codecName(ct.t.Name)

		w.lines(
			"",
			fmt.Sprintf("/// <summary>The %s %s.</summary>", ct.t.Kind, ct.t.Name),
			fmt.Sprintf("public static readonly %s %s =", typ, ct.name),
		)
		w.in()
		w.line(fmt.Sprintf("new %s(%d, %s, %s.Read%s, %s%s.Json%s);",
			typ, ct.t.ID, csString(ct.t.Name), g.wireClass(), codec, extra, g.wireClass(), codec))
		w.out()

		registered = append(registered, ct.name)
	}

	w.lines(
		"",
		"/// <summary>Every registered type. A session is made from it.</summary>",
		"public static readonly "+csRuntime+"Schema Schema = new "+csRuntime+"Schema(",
	)
	w.in()
	w.line("ProtocolEpoch,")

	if len(registered) == 0 {
		w.line("SchemaHash);")
	} else {
		w.line("SchemaHash,")
	}

	for i, name := range registered {
		end := ","
		if i == len(registered)-1 {
			end = ");"
		}

		w.line(name + end)
	}

	w.out()
	w.line("}")
}

// file assembles the generated file.
func (g *csGen) file() []byte {
	body := &csWriter{depth: 1}

	for _, ct := range g.types {
		g.structDecl(body, ct)
	}

	for _, mod := range g.modules {
		g.apiClass(body, mod)
	}

	g.shardDecl(body)
	g.schemaDecl(body)

	codecs := &csWriter{depth: 2}
	for _, ct := range g.types {
		g.codec(codecs, ct)
	}

	hash := g.lock.Hash()

	out := &csWriter{}
	out.lines(
		"// Code generated by world gen. DO NOT EDIT.",
		"//",
		"// The C# client code for the wire schema that world.lock pins, at protocol epoch "+
			strconv.FormatUint(uint64(g.lock.Epoch), 10)+" and",
		fmt.Sprintf("// schema hash %x. It needs the WorldEngine.World runtime and nothing else.", hash[:6]),
		"",
		"#nullable enable",
		"",
		"namespace "+g.ns,
		"{",
	)

	// The first declaration follows the brace with no blank line.
	out.b.WriteString(strings.TrimPrefix(body.b.String(), "\n"))

	out.lines(
		"",
		"/// <summary>The readers and writers of the types above, for the generated code alone.</summary>",
		"internal static class "+g.wireClass(),
		"{",
	)

	for _, name := range g.zeroOrder {
		out.line(g.zeros[name])
	}

	slices.Sort(g.unwrapOrder)

	unwraps := make([]string, 0, len(g.unwrapOrder))
	for _, name := range g.unwrapOrder {
		unwraps = append(unwraps, "\n"+g.unwrap[name])
	}

	members := codecs.b.String() + strings.Join(unwraps, "")
	if len(g.zeroOrder) == 0 {
		members = strings.TrimPrefix(members, "\n")
	}

	out.b.WriteString(members)
	out.lines("}", "}")

	return []byte(out.b.String())
}
