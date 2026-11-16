"""Puter's config.json for hack/puter/install.sh, from the environment it sets: deep-merged by Puter
over its bundled config.default.json (Puter 26.11, /etc/puter/config.json)."""
import json, os
e = os.environ
d = e["DOMAIN"]
c = {
    "env": "prod",
    "domain": d,
    "protocol": e["PROTOCOL"],
    "pub_port": int(e["PUBLIC_PORT"]),
    "static_hosting_domain": "site." + d,
    "static_hosting_domain_alt": "host." + d,
    "private_app_hosting_domain": "app." + d,
    "private_app_hosting_domain_alt": "dev." + d,
    "jwt_secret_v2": e["JWT"],
    "url_signature_secret": e["URLSIG"],
    # One replica on its own volume: SQLite, Puter's embedded DynamoDB (dynalite) and its local
    # object store, no MariaDB, Valkey, DynamoDB or bucket (docs/guides/puter.md says when to move
    # to the full stack). Their defaults are under ./volatile/runtime, which the image lacks.
    "database": {"engine": "sqlite", "path": "/var/puter/puter-database.sqlite"},
    "dynamo": {"path": "/var/puter/puter-ddb"},
    "s3": {"localConfig": {"dataDir": "/var/puter/fauxqs-data", "s3StorageDir": "/var/puter/fauxqs-s3-data"}},
    # The platform's models only, through the adapter; the platform's key carries the budget.
    "providers": {"ollama": {"apiBaseUrl": "http://puter-model-adapter.%s.svc.cluster.local:11434" % e["NS"]}},
    "unlimitedMetering": True,
    "meteringEnforcement": {"subscriptions": False},
    "disable_user_signup": e["ALLOW_SIGNUP"] != "1",
    "captcha": {"enabled": False},
    "trust_proxy": 1,
}
if e["OIDC_SECRET"]:
    dex = "http://dex.%s.svc.cluster.local:5556/dex" % e["AGENTIDP_NAMESPACE"]
    c["oidc"] = {"providers": {"agentidp": {
        "client_id": "puter",
        "client_secret": e["OIDC_SECRET"],
        "authorization_endpoint": e["EXTERNAL_URL"] + "/dex/auth",
        "token_endpoint": dex + "/token",
        "userinfo_endpoint": dex + "/userinfo",
        "scopes": "openid email profile",
    }}}
print(json.dumps(c, indent=2))
