// New API requires a static model declaration at plugin-install time.
// Pipe the target gateway project's GET /v1/models response into this command.
import { readFileSync } from "node:fs";

const catalog = JSON.parse(readFileSync(0, "utf8"));
if (!Array.isArray(catalog.data)) throw new Error("Expected a /v1/models response with a data array");
const ids = [...new Set(catalog.data
  .filter(model => model.output_type === "video" || model.type === "video")
  .map(model => model.id))];
if (!ids.length || ids.some(id => typeof id !== "string" || !/^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,159}$/.test(id))) {
  throw new Error("The project catalog must contain valid video model IDs");
}
const template = readFileSync(new URL("./plugin.js", import.meta.url), "utf8");
const declaration = /^  models: \[\n[\s\S]*?^  \],$/m;
if (!declaration.test(template)) throw new Error("Missing plugin model declaration");
process.stdout.write(template.replace(declaration, () => "  models: " + JSON.stringify(ids) + ","));
