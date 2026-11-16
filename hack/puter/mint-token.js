// Mints a Puter access token confined to one folder, for hack/puter/agent-files.sh. Run inside
// Puter's pod (node is there; Puter answers on 127.0.0.1:4100 and routes on the Host header). Reads
// {username, password, domain, root} from stdin: signs in, makes the folder (and its parents), and
// prints a token whose one permission is fs:<folder uid>:write, so Puter itself refuses the token
// anything outside it.
const http = require('node:http');

function call(host, path, body, token) {
    return new Promise((resolve, reject) => {
        const data = JSON.stringify(body);
        const req = http.request({
            host: '127.0.0.1', port: 4100, path, method: 'POST',
            headers: {
                Host: host, 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(data),
                ...(token ? { Authorization: `Bearer ${token}` } : {}),
            },
        }, (res) => {
            let out = '';
            res.on('data', (c) => { out += c; });
            res.on('end', () => {
                if (res.statusCode >= 300) return reject(new Error(`${path}: ${res.statusCode} ${out}`));
                resolve(out ? JSON.parse(out) : {});
            });
        });
        req.on('error', reject);
        req.end(data);
    });
}

let input = '';
process.stdin.on('data', (c) => { input += c; }).on('end', async () => {
    try {
        const { username, password, domain, root } = JSON.parse(input);
        const login = await call(domain, '/login', { username, password });
        if (!login.token) throw new Error(`/login: no token (next step ${login.next_step})`);
        const api = `api.${domain}`;
        await call(api, '/fs/mkdir', { path: root, create_missing_parents: true }, login.token)
            .catch((e) => { if (!/already exists|exists/i.test(e.message)) throw e; });
        // Granted by the folder's uid, the form Puter's own scoped-token tests use; the grant
        // reaches everything under the folder (a path-form grant answered "Subject does not exist").
        const { uid } = await call(api, '/stat', { path: root }, login.token);
        if (!uid) throw new Error(`/stat ${root}: no uid`);
        const { token } = await call(api, '/auth/create-access-token',
            { permissions: [`fs:${uid}:write`], label: 'agent-idp puter-mcp' }, login.token);
        process.stdout.write(token);
    } catch (e) {
        console.error(e.message);
        process.exit(1);
    }
});
