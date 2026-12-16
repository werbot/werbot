package recstore

// SetEndpointName makes s check ep as its configured endpoint while its
// requests still go to the client's endpoint (a loopback fake), so a test of
// a host rule never reaches the named host.
func SetEndpointName(s *S3, ep string) { s.endpoint = ep }
