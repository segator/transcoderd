# Design: fix download filename encoding

The download response currently applies `url.PathEscape` to the filename and inserts the result directly into `filename*`. A URL path segment and an RFC 5987 extended parameter have different allowed character sets. A semicolon can therefore remain literal and be parsed as a parameter delimiter by `mime.ParseMediaType` on the worker.

Build the complete header with `mime.FormatMediaType("attachment", map[string]string{"filename": name})`. Go's MIME formatter applies the encoding rules for extended parameters and keeps the existing worker parser and wire contract intact. Add a handler test that parses the response header and checks the exact original filename for a value containing semicolon, percent, plus, hash, and spaces.
