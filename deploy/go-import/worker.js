// Serves Go's vanity-import metadata for istando.dev, so
// `go install istando.dev/cmd/istando@latest` resolves to the GitHub repo.
// Everything else redirects to the repository.
const MODULE = "istando.dev";
const REPO = "https://github.com/alpenlogic/istando";

export default {
  async fetch(request) {
    const url = new URL(request.url);
    if (url.searchParams.get("go-get") === "1") {
      const body = `<!doctype html>
<html><head>
<meta name="go-import" content="${MODULE} git ${REPO}">
<meta name="go-source" content="${MODULE} ${REPO} ${REPO}/tree/main{/dir} ${REPO}/blob/main{/dir}/{file}#L{line}">
</head><body>go get ${MODULE}</body></html>`;
      return new Response(body, { headers: { "content-type": "text/html; charset=utf-8" } });
    }
    return Response.redirect(REPO + (url.pathname === "/" ? "" : "/tree/main" + url.pathname), 302);
  },
};
