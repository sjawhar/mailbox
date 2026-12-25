package send

// buildForwardMIME builds a forward without attachments with fixed mixed and
// alternative boundaries, for golden tests of the wire form.
func buildForwardMIME(env *Envelope, original []byte, boundary, alternativeBoundary string) ([]byte, error) {
	html, err := RenderHTML(env.Body)
	if err != nil {
		return nil, err
	}
	message, _, err := buildMixedMIME(env, original, boundary, alternativeBoundary, html)
	return message, err
}
