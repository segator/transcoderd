# Fix download filename encoding

## Why

The download handler builds the RFC 5987 `Content-Disposition` parameter with URL path escaping. Some valid media filenames contain characters that remain unescaped in a URL path segment but are structural in a media type parameter. The worker then rejects the response header and retries the download indefinitely.

## What changes

Use Go's MIME parameter formatter for the attachment filename and cover names containing MIME separators and URL-reserved characters with a server regression test.

## Capabilities

- `media-transfer`: preserve the original filename in a valid RFC 5987 `Content-Disposition` parameter for every supported filename.
