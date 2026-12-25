"""Check the browser's document requests and decode filters for mock libraries."""

from urllib.parse import parse_qs


def document_params(request, url):
    if url.path == "/api/v1/documents/search":
        assert request.method == "POST" and not url.query
        assert request.headers["content-type"].split(";")[0] == "application/json"
        params = request.post_data_json
        assert params["q"] and params["q"] == params["q"].strip()
        assert type(params["limit"]) is int and type(params["offset"]) is int
        assert type(params.get("semantic", False)) is bool
        assert type(params.get("duplicates", False)) is bool
        assert type(params.get("collection", 0)) is int
        assert isinstance(params.get("ids", ""), str)
        return params
    if url.path == "/api/v1/documents" and request.method == "GET":
        fields = parse_qs(url.query, keep_blank_values=True)
        assert "q" not in fields and "semantic" not in fields
        params = {key: values[0] for key, values in fields.items()}
        for key in ("limit", "offset", "collection"):
            if key in params:
                params[key] = int(params[key])
        if "duplicates" in params:
            params["duplicates"] = params["duplicates"] == "true"
        return params
