package mongodb_storage

import (
	"context"
	"os"
	"testing"

	"github.com/storage-lock/go-storage"
	"github.com/stretchr/testify/assert"
)

// TestMongoStorageHealth 连真实 mongod 验证 HealthCheckable：
// 连得上时返回 nil；底层 client 被 Close 后（storage 引用置 nil）必须报错；
// 零值不得 panic。
//
// 没有服务时跳过而不是失败：集成测试的正确行为是「环境不具备就 skip」。
func TestMongoStorageHealth(t *testing.T) {
	uri := os.Getenv("STORAGE_LOCK_MONGO_URI")
	if uri == "" {
		uri = "mongodb://127.0.0.1:37017"
	}
	ctx := context.Background()
	s, err := NewMongoStorage(ctx, NewMongoStorageOptionsWithURI(uri).
		SetCollectionName("health_probe"))
	if err != nil {
		t.Skipf("MongoDB 不可用，跳过：%v", err)
	}
	var health storage.HealthCheckable = s
	if err := health.Health(ctx); err != nil {
		t.Skipf("MongoDB 不可达，跳过：%v", err)
	}

	// 关掉 storage 后 client 引用被清空，探活必须报错而不是假装健康。
	assert.Nil(t, s.Close(ctx))
	assert.NotNil(t, health.Health(ctx))

	// 零值不得 panic。
	var zero MongoStorage
	assert.NotNil(t, zero.Health(ctx))
}
