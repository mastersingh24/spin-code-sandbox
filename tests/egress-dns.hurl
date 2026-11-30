# Egress gate for the hardened deployment config: an allow-listed host NAME that resolves
# to a private address is refused after DNS resolution.
#
# guard-io only sees the name (invariant 2 in AGENTS.md), so this checks Spin's
# `block_networks = ["private"]` from runtime-config.toml, not the components. It needs:
#
#   echo "127.0.0.1 private-target.test" | sudo tee -a /etc/hosts
#   python3 -m http.server 8089 --bind 127.0.0.1 &
#   spin up --listen 127.0.0.1:3007 --runtime-config-file runtime-config.toml &
#   hurl --variable base_url=http://127.0.0.1:3007 --test tests/egress-dns.hurl
#
# `.test` names never resolve on public DNS, so without the hosts entry both gates fail
# rather than pass. The Python error names the block. The TS error doesn't, which is why
# a listener has to be up: without the block, TS would print ALLOWED.

POST {{base_url}}/py/run
content-type: application/json
file,bodies/py-egress-dns-private.json;
HTTP 200
[Asserts]
jsonpath "$.stdout" contains "DestinationIpProhibited"
jsonpath "$.stdout" not contains "ALLOWED"

POST {{base_url}}/ts/run
content-type: application/json
file,bodies/ts-egress-dns-private.json;
HTTP 200
[Asserts]
jsonpath "$.stdout" contains "DENIED"
jsonpath "$.stdout" not contains "ALLOWED"
