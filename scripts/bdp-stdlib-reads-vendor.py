"""Build the experimental Beads read installation from the pinned Set 1 output.

Run with Python 3.11 and PyYAML 6.0.5, passing the directory emitted by
gastownhall/bdp scripts/set1/build.py at 02486238b82b9c41fe9bc6a6de13597902feda11.
The provider chooses its own local IDs. Clients must discover those IDs.
"""
import hashlib
import json
from pathlib import Path
import sys

import yaml

source = Path(sys.argv[1])
output = Path(__file__).resolve().parents[1] / "internal/httpapi/bdpcatalog/reads"
pin = "122dfdcda66e97a8bf6b08bd93fe56d48bb733b678cf65700cb52180be4aae8a"


def checked(name, digest):
    data = (source / name).read_bytes()
    if hashlib.sha256(data).hexdigest() != digest:
        raise ValueError(f"unexpected digest for {name}")
    return data


manifest = json.loads(checked("manifest.json", pin))
rev = manifest["bdp"]


def read(name):
    return checked(name, manifest["sha256"][name])


defs = json.loads(read("set1.schema.json"))["$defs"]
ops = json.loads(read("operations.json"))
stdlib = yaml.safe_load(read("stdlib.yaml"))
bundle = {}


def shape(schema):
    closure = {}

    def visit(node):
        if isinstance(node, list):
            for value in node:
                visit(value)
        elif isinstance(node, dict):
            if "$ref" in node:
                key = node["$ref"].removeprefix("#/$defs/")
                if key not in closure:
                    closure[key] = defs[key]
                    visit(defs[key])
            for value in node.values():
                visit(value)

    visit(schema)
    bundle.update(closure)
    value = dict(schema)
    if closure:
        value["$defs"] = closure
    return {"kind": "json-type", "jsonSchema": {"kind": "inline",
            "text": json.dumps(value, separators=(",", ":"))}}


members = []
types = {}
expected = {"count", "graph", "query", "search"}
assert set(stdlib["operations"]) == expected
for name in sorted(expected):
    path = "stdlib/" + name
    op = ops[path]
    decl = stdlib["operations"][name]
    assert op["memberName"] == name and op["transport"] == "Call" and decl["safe"]
    assert op["packageAuthority"] == stdlib["authority"]
    args = defs[op["arguments"].removeprefix("#/$defs/")]
    bundle["Args_" + name] = args
    assert "scope" not in args["properties"] and args["additionalProperties"] is False
    params = []
    index = {}
    for key, schema in args["properties"].items():
        hint = decl["parameters"][key].get("$metadata", {})
        param = {"name": key, "required": key in args.get("required", []), "type": shape(schema)}
        if "default" in decl["parameters"][key]:
            default = decl["parameters"][key]["default"]
            if isinstance(default, float) and default.is_integer():
                default = int(default)
            hint.setdefault("extern.cli", {})["default"] = default
        if "extern.cli" in hint:
            param["metadata"] = {"extern": {"cli": hint["extern.cli"]}}
        if "description" in hint:
            param["about"] = hint["description"]
        params.append(param)
        index[key] = name + "_" + key
        bundle[index[key]] = schema
    success = {"$ref": op["success"]}
    bundle[name + "_success"] = success
    types[path] = {"parameters": index, "returns": name + "_success"}
    body = {"memberName": name, "packageAuthority": op["packageAuthority"], "safe": True,
            "responseFormat": op["responseFormat"],
            "signature": {"parameters": params, "success": shape(success)}}
    members.append({"id": {"id": "sys/packages/" + path, "rev": rev},
                    "type": "package/Operation", "storageClass": "intrinsic",
                    "authority": {"scope": "uri", "id": "urn:beads:rc6:package", "rev": rev},
                    "body": body, "metadata": {"extern": {"cli": decl["$metadata"]["extern.cli"]}}})

# The Go validator already enforces integral values for type integer.
if bundle["model.integer"] != {"type": "integer", "multipleOf": 1}:
    raise ValueError("recheck integer constraints")
bundle["model.integer"] = {"type": "integer"}
output.mkdir(exist_ok=True)
lines = ["commit " + rev, "manifest " + pin]
for name, value in [("core.schema.json", {"$defs": bundle}), ("members.json", members),
                    ("types.json", types)]:
    data = (json.dumps(value, indent=2) + "\n").encode()
    (output / name).write_bytes(data)
    lines.append(f"file {hashlib.sha256(data).hexdigest()} {name} {name}")
(output / "PIN").write_text("\n".join(lines) + "\n")
