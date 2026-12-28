Fixed a panic when decoding a binary/plain payload into a non-empty interface such as `io.Reader`; it now returns an error.
