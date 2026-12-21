"""Build the local RC7 Model installation from the pinned distribution.

Run with Python 3.11 and PyYAML 6.0.5. This is an installation artifact,
separate from the compiler bundle. No package ID is a client routing rule.
"""
import hashlib
import json
from pathlib import Path

import yaml


ROOT = Path(__file__).resolve().parent
PIN = "2845570a808e2caf2898efebda2d9259611938b813b88cdde9bd93c284c525fd"


def read(name, digest):
    payload = (ROOT / "rc7" / name).read_bytes()
    if hashlib.sha256(payload).hexdigest() != digest:
        raise ValueError(f"source changed: {name}")
    return payload


manifest = json.loads(read("manifest.json", PIN))
hashes = manifest["sha256"]
model = yaml.safe_load(read("model.yaml", hashes["model.yaml"]))
defs = json.loads(read("set1.schema.json", hashes["set1.schema.json"]))["$defs"]
authority = model["authority"]
prefix = "sys/packages/model"


def inline(schema):
    # Recursive BeadSchema and typed maps have no finite native expansion.
    # Keep their local definitions self-contained, never relative to a bundle.
    closure = {}

    def visit(node):
        if isinstance(node, dict):
            if "$ref" in node:
                key = node["$ref"].removeprefix("#/$defs/")
                if key not in closure:
                    closure[key] = defs[key]
                    visit(defs[key])
            for child in node.values():
                visit(child)
        elif isinstance(node, list):
            for child in node:
                visit(child)

    visit(schema)
    text = json.dumps({**schema, "$defs": closure}, separators=(",", ":"))
    return {"kind": "json-type", "jsonSchema": {"kind": "inline", "text": text}}


def shape(field, schema):
    name = field.get("type")
    if name == "BeadSchema":
        return inline(schema)
    if name in model["beadSchemas"]:
        return shape(model["beadSchemas"][name], defs["model." + name])
    if name in ("string", "bool", "number", "integer"):
        result = {"kind": "scalar", "of": name}
        constraints = {k: field[k] for k in ("pattern", "format") if k in field}
        if constraints:
            result["constraints"] = constraints
        return result
    if name == "any":
        return {"kind": "any"}
    if name == "null":
        return {"kind": "literal", "value": None}
    if name == "array":
        return {"kind": "array", "element": shape(field["items"], schema["items"])}
    if "anyOf" in field:
        return {"kind": "union", "options": [
            shape(f, s) for f, s in zip(field["anyOf"], schema["anyOf"], strict=True)
        ]}
    if "properties" not in field:
        raise ValueError(field)
    extra = field.get("additionalProperties")
    if extra and extra != {"type": "any"}:
        return inline(schema)
    props = []
    for key, child in field["properties"].items():
        prop = {"name": key, "type": shape(child, schema["properties"][key]),
                "required": not child.get("optional", False)}
        if "access" in child:
            prop["access"] = child["access"]
        props.append(prop)
    return {"kind": "record", "properties": props, "open": bool(extra)}


def install():
    types = model["beadTypes"]
    members = {name: {"id": f"{prefix}/{name}"} for name in types}
    body = {"name": model["package"], "version": model["version"],
            "packageAuthority": authority, "imports": {}, "members": members}
    yield {"id": {"id": prefix}, "type": "Package", "authority": authority, "body": body}
    for name, decl in types.items():
        chain = []
        parent = decl.get("refines")
        while parent:
            if len(chain) >= len(types):
                raise ValueError("cyclic Model hierarchy")
            chain.append({"authority": authority, "type": parent})
            parent = types[parent].get("refines")
        body = {"memberName": name, "packageAuthority": authority,
                "bodySchema": shape(decl, defs["model." + name]), "supertypes": chain}
        if chain:
            body["refines"] = chain[0]
        yield {"id": members[name], "type": "BeadType", "authority": authority, "body": body}


def core_types():
    """Publish Core type descriptors independently of transfer availability."""
    core = yaml.safe_load(read("core.yaml", hashes["core.yaml"]))
    if set(core["beadTypes"]) != {"Alias", "Capabilities"}:
        raise ValueError("review new Core types before publishing")
    for name, decl in core["beadTypes"].items():
        if decl["refines"] != "model.Bead":
            raise ValueError("unexpected Core hierarchy")
        parent = {"authority": authority, "type": "Bead"}
        properties = []
        for key, field in decl["properties"].items():
            schema = defs["core." + name]["properties"][key]
            # Keep the nominal target navigable. Capabilities embeds the
            # exact nested schema closures from the same distribution.
            value = inline(schema)
            if field.get("type") == "ref":
                if field["arguments"] != [{"type": "any"}]:
                    raise ValueError("expected unrestricted alias target")
                value = {"kind": "ref"}
            properties.append({"name": key, "type": value,
                               "required": not field.get("optional", False)})
        body = {"memberName": name, "packageAuthority": core["authority"],
                "bodySchema": {"kind": "record", "properties": properties, "open": False},
                "supertypes": [parent], "refines": parent}
        yield {"id": {"id": "sys/packages/core/" + name}, "type": "BeadType",
               "authority": authority, "body": body}


def export_member():
    core = yaml.safe_load(read("core.yaml", hashes["core.yaml"]))
    assert core["operations"]["export"] == {
        "parameters": {"history": {"type": "bool", "optional": True}},
        "success": {"type": "sequence", "items": {"type": "ExportRecord"}},
        "safe": True, "idempotent": True,
    }
    return {
        "id": {"id": "sys/packages/core/export"}, "type": "Operation",
        "authority": authority, "storageClass": "intrinsic",
        "body": {
            "memberName": "export", "packageAuthority": core["authority"],
            "about": "Stream the scope backup as JSONL.",
            "safe": True, "idempotent": True,
            "signature": {
                "parameters": [{"name": "history", "required": False,
                                "type": {"kind": "scalar", "of": "bool"}}],
                "success": {"kind": "sequence", "element": inline({"$ref": "#/$defs/core.ExportRecord"})},
            },
        },
    }


def import_member():
    core = yaml.safe_load(read("core.yaml", hashes["core.yaml"]))
    assert core["operations"]["import"] == {
        "parameters": {
            "records": {"type": "sequence", "items": {"type": "ExportRecord"}},
            "dryRun": {"type": "bool", "optional": True},
            "conflict": {"type": "ImportPolicy", "optional": True},
        },
        "success": {"type": "ImportReport"},
    }
    return {
        "id": {"id": "sys/packages/core/import"}, "type": "Operation",
        "authority": authority, "storageClass": "intrinsic",
        "body": {
            "memberName": "import", "packageAuthority": core["authority"],
            "about": "Apply a JSONL backup to this scope.",
            "safe": False, "idempotent": False,
            "signature": {
                "parameters": [
                    {"name": "records", "required": True,
                     "type": {"kind": "sequence", "element": inline({"$ref": "#/$defs/core.ExportRecord"})}},
                    {"name": "dryRun", "required": False, "type": {"kind": "scalar", "of": "bool"}},
                    {"name": "conflict", "required": False, "type": inline({"$ref": "#/$defs/core.ImportPolicy"})},
                ],
                "success": inline({"$ref": "#/$defs/core.ImportReport"}),
            },
        },
    }


if __name__ == "__main__":
    output = json.dumps(list(install()), indent=2, ensure_ascii=False) + "\n"
    (ROOT / "rc7_model.json").write_text(output, encoding="utf-8")
    output = json.dumps(list(core_types()), indent=2, ensure_ascii=False) + "\n"
    (ROOT / "rc7_core_types.json").write_text(output, encoding="utf-8")
    output = json.dumps(export_member(), indent=2, ensure_ascii=False) + "\n"
    (ROOT / "rc7_export.json").write_text(output, encoding="utf-8")
    output = json.dumps(import_member(), indent=2, ensure_ascii=False) + "\n"
    (ROOT / "rc7_import.json").write_text(output, encoding="utf-8")
