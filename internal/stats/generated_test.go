package stats

import "testing"

// Generated files are left out of size and familiarity: protobuf and gRPC output, gqlgen's generated.go, mocks,
// lockfiles. Hand-written code, the .proto files included, is not.
func TestGenerated(t *testing.T) {
	for p, want := range map[string]bool{
		"api/pb/storepb/v1/store_service.pb.go": true, "api/x.pb.gw.go": true, "api/x_grpc.pb.go": true,
		"api/x.pb.validate.go": true, "db/models.gen.go": true, "db/models_gen.go": true, "backend/generated.go": true,
		"k8s/zz_generated.deepcopy.go": true, "api/thing_generated.go": true, "billing/mocks/service.go": true,
		"mocks/client.go": true, "payments/mock_client.go": true, "go.sum": true, "web/package-lock.json": true,
		"web/yarn.lock": true, "web/pnpm-lock.yaml": true, "vendor/x/y.go": true,
		"api/proto/storepb/v1/store_service.proto": false, "billing/plans.go": false, "go.mod": false,
		"billing/mocking.go": false, "web/src/generatedHelpers.ts": false, "server/mock_test_data.json": true,
	} {
		if Generated(p) != want {
			t.Errorf("Generated(%q) = %v, want %v", p, !want, want)
		}
	}
}
