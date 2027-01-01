# api/fixtures

JSON objects of the public contract, each as the log codec writes it: one line of compact JSON, keys in proto field order, ending with a newline.

A fixture lives at `<Type>/<case>.json`, where `<Type>` is the name of a schema in `paddock.core.v1` or `paddock.public.v1` (design/spec/264-api-and-sdk.md section 8.1). The golden tests of the Go and TypeScript SDKs decode every fixture as its type and encode it back, and fail unless the result equals the file byte for byte.
