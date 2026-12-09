package synthrepo

// ScriptRelationsFixture has colliding module names in independent services,
// one-hop Python re-exports, typed receivers, TS paths and JSX evidence.
func ScriptRelationsFixture() map[string]string {
	return map[string]string{
		"a/pyproject.toml":       "[project]\nname='a'\n",
		"a/pkg/__init__.py":      "from .impl import target as public, Worker\nfrom remote import send_external as outbound\n",
		"a/pkg/impl.py":          "def target():\n    pass\nclass Worker:\n    def send(self):\n        pass\n",
		"a/main.py":              "from pkg import public as alias, Worker\nimport pkg.impl as lib\ndef run(w: Worker):\n    alias()\n    w.send()\n    obj = Worker()\n    obj.send()\n    lib.target()\n    unknown.send()\n",
		"b/pyproject.toml":       "[project]\nname='b'\n",
		"b/pkg/impl.py":          "def target():\n    pass\n",
		"b/main.py":              "from pkg.impl import target\ndef run():\n    target()\n",
		"loose/client.py":        "from pkg.impl import target\ndef loose():\n    target()\n",
		"b/remote.py":            "def send_external():\n    pass\n",
		"a/external.py":          "from remote import send_external\ndef run_external():\n    send_external()\n",
		"a/reexport_external.py": "from pkg import outbound\ndef run_reexport():\n    outbound()\n",
		"b/local.py":             "from remote import send_external\ndef run_local():\n    send_external()\n",
		"loose/unique.py":        "from remote import send_external\ndef run_unique():\n    send_external()\n",
		"web/package.json":       "{\"name\":\"web\"}",
		"web/tsconfig.json":      "{ // aliases\n \"compilerOptions\":{\"baseUrl\":\".\",\"paths\":{\"@/*\":[\"src/*\"],},},}\n",
		"web/src/lib.ts":         "export function target() {}\nexport class Client { send() {} }\n",
		"web/src/index.ts":       "export {target as bar, Client} from './lib';\n",
		"web/src/Comp.tsx":       "export default function Comp() { return <div />; }\n",
		"web/src/app.tsx":        "import { bar as alias, Client } from '@/index';\nimport Comp from './Comp';\nfunction run(c: Client) {\n alias();\n const obj = new Client();\n obj.send();\n c.send();\n const view = <Comp />;\n unknown.send();\n}\n",
	}
}
