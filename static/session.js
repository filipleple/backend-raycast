// Logs this browser into the game with its 629fm account. The server keeps
// the 629fm session in an HttpOnly cookie; this file only asks it who we are,
// logs in with a 629fm username + password, or (when the game is served from
// 629fm's own origin) hands over the session 629fm already keeps in
// localStorage, so a logged-in 629fm user needs no second login.
//
// URLs are relative on purpose: the game may live under a path prefix.
const MANAGER_TOKEN_KEY = "629:principalSessionToken";

async function sessionRequest(path, options) {
    try {
        const res = await fetch(path, options);
        const data = await res.json().catch(() => ({}));
        if (!res.ok) return { error: data.error || `HTTP ${res.status}`, status: res.status };
        return { user: data };
    } catch (e) {
        return { error: "server unreachable" };
    }
}

// startSession resolves to {user} or {error, status}; never rejects.
// status 401 means "log in".
async function startSession() {
    const current = await sessionRequest("session", { method: "GET" });
    if (current.user || current.status !== 401) return current;

    let token = null;
    try { token = localStorage.getItem(MANAGER_TOKEN_KEY); } catch (e) {}
    if (!token) return current;
    return sessionRequest("session", {
        method: "POST",
        headers: { Authorization: "Bearer " + token },
    });
}

// login resolves to {user} or {error}; never rejects.
function login(username, password) {
    return sessionRequest("login", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ username, password }),
    });
}

function logout() {
    return sessionRequest("logout", { method: "POST" });
}

// Server-sent paths (/ost/..., /picture/...) are root-relative; resolve them
// against the page so they land under the game's prefix.
function gameURL(path) {
    return path.replace(/^\//, "");
}
