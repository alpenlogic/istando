// Serves Go's vanity-import metadata for istando.dev, so
// `go install istando.dev/cmd/istando@latest` resolves to the GitHub repo.
// istando.dev/nod is its own module and repository. Everything else
// redirects to the repository.
const MODULES = [
  { prefix: "/nod", module: "istando.dev/nod", repo: "https://github.com/alpenlogic/nod" },
  { prefix: "", module: "istando.dev", repo: "https://github.com/alpenlogic/istando" },
];

export default {
  async fetch(request) {
    const url = new URL(request.url);
    const m = MODULES.find((m) => url.pathname === m.prefix || url.pathname.startsWith(m.prefix + "/"));
    const MODULE = m.module, REPO = m.repo;
    const rest = url.pathname.slice(m.prefix.length);
    if (url.searchParams.get("go-get") === "1") {
      const body = `<!doctype html>
<html><head>
<meta name="go-import" content="${MODULE} git ${REPO}">
<meta name="go-source" content="${MODULE} ${REPO} ${REPO}/tree/main{/dir} ${REPO}/blob/main{/dir}/{file}#L{line}">
</head><body>go get ${MODULE}</body></html>`;
      return new Response(body, { headers: { "content-type": "text/html; charset=utf-8" } });
    }
    return Response.redirect(REPO + (rest === "" || rest === "/" ? "" : "/tree/main" + rest), 302);
  },
};
