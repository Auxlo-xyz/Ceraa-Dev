// Forwards a single file upload to the ceraa package registry on GitLab.
// The caller authenticates with a GitLab token in the PRIVATE-TOKEN header;
// this worker never stores it and never logs it.
const PROJECT = "88247287";
const BASE = "https://gitlab.com/api/v4/projects/" + PROJECT + "/packages/generic/ceraa/";

export default {
  async fetch(request) {
    try {
      if (request.method !== "POST") return new Response("method not allowed\n", { status: 405 });
      const url = new URL(request.url);
      // Path shape: /upload/<version>/<filename>
      const parts = url.pathname.split("/").filter(Boolean);
      if (parts.length !== 3 || parts[0] !== "upload") return new Response("bad path\n", { status: 404 });
      const token = request.headers.get("PRIVATE-TOKEN");
      if (!token) return new Response("missing PRIVATE-TOKEN\n", { status: 401 });
      const target = BASE + encodeURIComponent(parts[1]) + "/" + encodeURIComponent(decodeURIComponent(parts[2]));
      const ct = request.headers.get("content-type") || "";
      let body;
      if (ct.includes("multipart/form-data")) {
        const form = await request.formData();
        const f = form.get("file");
        if (!f || typeof f === "string") return new Response("missing file part\n", { status: 400 });
        body = f;
      } else if (ct.includes("application/json")) {
        const j = await request.json();
        const u = j && j.file_url;
        if (typeof u !== "string" || !/^https?:\/\//.test(u)) {
          return new Response("missing file_url\n", { status: 400 });
        }
        const src = await fetch(u);
        if (!src.ok) return new Response("file_url fetch failed: " + src.status + "\n", { status: 502 });
        body = src.body;
      } else {
        return new Response("unsupported content type: " + ct + "\n", { status: 415 });
      }
      const upstream = await fetch(target, {
        method: "PUT",
        headers: { "PRIVATE-TOKEN": token, "Content-Type": "application/octet-stream" },
        body,
      });
      const text = await upstream.text();
      return new Response(text, {
        status: upstream.status,
        headers: { "content-type": upstream.headers.get("content-type") || "text/plain" },
      });
    } catch (e) {
      return new Response("worker error: " + (e && e.message ? e.message : String(e)) + "\n", { status: 500 });
    }
  },
};
