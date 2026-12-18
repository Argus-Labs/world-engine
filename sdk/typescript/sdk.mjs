// Compile the protocol with the runtime so installed games need no monorepo paths.
import { copyFileSync, mkdirSync, rmSync } from "node:fs";
import { dirname } from "node:path";

rmSync("dist", { recursive: true, force: true });
for (const file of [
  "buf/validate/validate_pb.ts",
  "worldengine/world/v3/frame_pb.ts",
  "worldengine/world/v3/session_pb.ts",
]) {
  mkdirSync(dirname("src/proto/" + file), { recursive: true });
  copyFileSync("../../proto/gen/ts/" + file, "src/proto/" + file);
}
