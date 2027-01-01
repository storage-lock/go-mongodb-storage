package mongodb_storage

import (
	"context"
	"errors"
	"fmt"
	"github.com/golang-infrastructure/go-iterator"
	ntp_time_provider "github.com/storage-lock/go-ntp-time-provider"
	"github.com/storage-lock/go-storage"
	storage_lock "github.com/storage-lock/go-storage-lock"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"
	"time"
)

// ------------------------------------------------ ---------------------------------------------------------------------

// MongoStorage MongoDB的存储引擎实现
type MongoStorage struct {
	options *MongoStorageOptions

	client     *mongo.Client
	database   *mongo.Database
	collection *mongo.Collection

	session mongoSession

	timeProvider storage.TimeProvider
}

var _ storage.Storage = &MongoStorage{}

// 集合操作默认走真实客户端。Collection 方法绑在具体类型上，测试通过替换这些函数覆盖分支。
var (
	mongoDatabase = func(client *mongo.Client, name string) *mongo.Database {
		return client.Database(name)
	}
	mongoCollection = func(database *mongo.Database, name string) *mongo.Collection {
		return database.Collection(name)
	}
	mongoStartSession = func(client *mongo.Client) (mongoSession, error) {
		return client.StartSession()
	}
	mongoUpdateOne = func(collection *mongo.Collection, ctx context.Context, filter, update any) (*mongo.UpdateResult, error) {
		return collection.UpdateOne(ctx, filter, update)
	}
	mongoInsertOne = func(collection *mongo.Collection, ctx context.Context, document any) (*mongo.InsertOneResult, error) {
		return collection.InsertOne(ctx, document)
	}
	mongoDeleteOne = func(collection *mongo.Collection, ctx context.Context, filter any) (*mongo.DeleteResult, error) {
		return collection.DeleteOne(ctx, filter)
	}
	mongoFindOne = func(collection *mongo.Collection, ctx context.Context, filter any) *mongo.SingleResult {
		return collection.FindOne(ctx, filter)
	}
	mongoFind = func(collection *mongo.Collection, ctx context.Context, filter any) (*mongo.Cursor, error) {
		return collection.Find(ctx, filter)
	}
	// mongoServerTime 读取服务端时间，测试通过替换它覆盖时间源分支。
	mongoServerTime = func(client *mongo.Client, databaseName string, ctx context.Context) (time.Time, error) {
		var result struct {
			LocalTime time.Time `bson:"localTime"`
		}
		opts := options.RunCmd().SetReadPreference(readpref.Primary())
		// hello 是任意库都能执行的诊断命令，不需要 admin 授权，
		// 因此优先在业务库上执行，避免只授权单库的部署因缺 admin 权限而失败。
		database := client.Database(databaseName)
		if err := database.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}, opts).Decode(&result); err != nil {
			return time.Time{}, err
		}
		if result.LocalTime.IsZero() {
			return time.Time{}, ErrMongoServerTimeUnavailable
		}
		return result.LocalTime, nil
	}
)

// mongoSession 只保留存储关闭时实际调用的方法。mongo.Session 含未导出方法，测试无法实现。
type mongoSession interface {
	EndSession(context.Context)
}

// NewMongoStorage 创建一个基于MongoDB的存储引擎
func NewMongoStorage(ctx context.Context, options *MongoStorageOptions) (*MongoStorage, error) {

	if err := options.Check(); err != nil {
		return nil, err
	}

	s := &MongoStorage{
		options: options,
	}

	err := s.Init(ctx)
	if err != nil {
		return nil, err
	}

	return s, nil
}

const MongoStorageName = "mongodb-storage"

func (x *MongoStorage) GetName() string {
	return MongoStorageName
}

// Capabilities 声明 MongoDB 存储支持的能力
// MongoDB 通过唯一索引 + 条件更新支持 CAS；
// 时间优先取服务端时间（hello 命令的 localTime），失败再退回可注入的 TimeProvider
// （缺省 nil 即纯服务端时间）。
//
// Watch 目前是 500ms 轮询（storage.NewPollingLockWatcher），**没有**使用 Change
// Streams：Change Streams 需要副本集/分片集群与额外权限，单节点部署会直接不可用；
// 轮询在所有部署形态下都能工作。能力声明是真实的（Watch 可用），实现是轮询降级。
func (x *MongoStorage) Capabilities() []storage.StorageCapability {
	return []storage.StorageCapability{
		storage.CapabilityCAS,
		storage.CapabilityReliableTime,
		storage.CapabilityWatch,
	}
}

func (x *MongoStorage) Init(ctx context.Context) error {
	client, err := x.options.ConnectionManager.Take(ctx)
	if err != nil {
		return err
	}
	database := mongoDatabase(client, x.options.DatabaseName)
	collection := mongoCollection(database, x.options.CollectionName)
	// 初始化
	session, err := mongoStartSession(client)
	if err != nil {
		return err
	}

	x.client = client
	x.session = session
	x.database = database
	x.collection = collection

	// MongoDB没找到好的方式拿服务器上的时间，于是就干脆使用NTP的时间了；
	// 允许通过 Options.TimeProvider 注入自定义时间源（比如内网 NTP、或测试/离线场景下
	// 的轻量实现），默认才回退到公共 NTP。
	if x.options.TimeProvider != nil {
		x.timeProvider = x.options.TimeProvider
	} else {
		x.timeProvider = ntp_time_provider.NewNTPTimeProvider(nil)
	}

	return nil
}

func (x *MongoStorage) UpdateWithVersion(ctx context.Context, lockId string, exceptedVersion, newVersion storage.Version, lockInformation *storage.LockInformation) error {
	filter := bson.M{
		"_id": bson.M{
			"$eq": lockId,
		},
		"version": bson.M{
			//"$eq": json.Number(strconv.FormatUint(uint64(exceptedVersion), 10)),
			"$eq": exceptedVersion,
		},
	}
	rs, err := mongoUpdateOne(x.collection, ctx, filter, bson.M{
		"$set": &MongoLock{
			ID:             lockId,
			OwnerId:        lockInformation.OwnerId,
			Version:        newVersion,
			LockJsonString: lockInformation.ToJsonString(),
		},
	})
	if err != nil {
		return err
	}
	// 漏洞修复：原用 ModifiedCount==0 判 miss，但 ModifiedCount 仅在文档"实际被修改"时才 +1；
	// 若 filter 匹配但 $set 的值与原值完全相同（理论场景），ModifiedCount 可能为 0 却并非 miss。
	// 改用 MatchedCount（filter 是否匹配到文档）判定，语义更准确。锁每次更新 version 自增，
	// 实际触发"匹配但未修改"概率极低，但用 MatchedCount 是正确判定。
	if rs.MatchedCount == 0 {
		return storage_lock.ErrVersionMiss
	}
	return nil
}

func (x *MongoStorage) CreateWithVersion(ctx context.Context, lockId string, version storage.Version, lockInformation *storage.LockInformation) error {
	_, err := mongoInsertOne(x.collection, ctx, &MongoLock{
		// 锁的ID作为唯一约束，保证同一个锁锁只会存在一个
		ID:             lockId,
		OwnerId:        lockInformation.OwnerId,
		Version:        version,
		LockJsonString: lockInformation.ToJsonString(),
	})
	// 要把ID重复错误转为storage_lock内部的版本miss错误
	if x.isDuplicateKey(err) {
		return storage_lock.ErrVersionMiss
	}
	return err
}

// 判断是否是id重复的错误
// 漏洞修复：原用 strings.Contains(err.Error(), "id dup key") 字符串匹配，依赖 driver 错误消息
// 文本，driver 版本升级或服务端消息变化会误判。改用 driver 标准函数 mongo.IsDuplicateKeyError。
func (x *MongoStorage) isDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	return mongo.IsDuplicateKeyError(err)
}

func (x *MongoStorage) DeleteWithVersion(ctx context.Context, lockId string, exceptedVersion storage.Version, lockInformation *storage.LockInformation) error {
	filter := bson.M{
		// 按照锁的ID作为索引删除
		"_id": bson.M{
			"$eq": lockId,
		},
		// 删除的时候保证是自己持有的锁，否则不应该删除成功
		"owner_id": bson.M{
			"$eq": lockInformation.OwnerId,
		},
		// 删除的时候确保版本是匹配的，否则不应该删除成功
		"version": bson.M{
			"$eq": exceptedVersion,
		},
	}
	rs, err := mongoDeleteOne(x.collection, ctx, filter)
	if err != nil {
		return err
	}
	if rs.DeletedCount == 0 {
		// 一次删除没命中，原因无法从 DeletedCount 本身区分：锁不存在、版本不匹配、
		// owner 不匹配（filter 同时带了 owner_id 与 version 两个条件）。按 storage.go
		// 的合约，DeleteWithVersion 的"没删到"统一是 ErrVersionMiss —— 对上层而言
		// 三者语义相同：这次条件删除的前提已不成立，不是存储故障，调用方按可重试处理
		// （go-storage-lock 的 tryUnlock / sweep 都是 errors.Is(err, ErrVersionMiss)）。
		// 为了不把"不存在"错报成"版本冲突"影响排障，这里再补一次只按 _id 的读探针：
		// 记录真的不存在时才返回 ErrLockNotFound（合约规定的硬错误）。
		if _, err := x.Get(ctx, lockId); err != nil && errors.Is(err, storage_lock.ErrLockNotFound) {
			return storage_lock.ErrLockNotFound
		}
		return storage_lock.ErrVersionMiss
	}
	return nil
}

func (x *MongoStorage) Get(ctx context.Context, lockId string) (string, error) {
	filter := bson.M{
		"_id": bson.M{
			"$eq": lockId,
		},
	}
	one := mongoFindOne(x.collection, ctx, filter)
	if one.Err() != nil {
		// 把锁不存在的错误统一为接口规定的错误以便上层能够统一处理，上层就不需要关心具体的实现细节了
		if errors.Is(one.Err(), mongo.ErrNoDocuments) {
			return "", storage_lock.ErrLockNotFound
		}
		// 如果是其它类型的错误，就直接返回了
		return "", one.Err()
	}
	mongoLock := &MongoLock{}
	err := one.Decode(mongoLock)
	if err != nil {
		return "", err
	}
	return mongoLock.LockJsonString, nil
}

// defaultGetTimeTimeout 是 GetTime 通过 NTP 兜底查询时间的总预算上限。
// NTPTimeProvider 内部最多轮询 9 个默认服务器，若调用方传入的 ctx 没有自带
// 截止时间（很常见，Lock/UnLock 的热路径大多用 context.Background()），
// 一旦部分/全部服务器不可达，单次 GetTime 可能被拖到 45s 量级，进而拖垮
// 依赖它的 Lock/UnLock 调用。这里兜底加一个上限，保证 GetTime 本身是有界的。
const defaultGetTimeTimeout = 10 * time.Second

func (x *MongoStorage) GetTime(ctx context.Context) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, defaultGetTimeTimeout)
	defer cancel()

	// 漏洞修复：原实现无条件走 NTP。NTP 依赖外网可达，每次 GetTime 都是一次公网
	// 往返（实测 5~15s），且各客户端各自锚定不同时间基准，会让"租约何时过期"在
	// 不同进程之间出现秒级漂移——租约可能被他人提前判为过期，直接破坏互斥性。
	// MongoDB 自身能给出服务端时间（hello 命令的 localTime），单次 RTT 即可拿到，
	// 且所有客户端读的是同一个时间基准。优先用它，失败才退回 NTP。
	if now, err := x.serverTime(ctx); err == nil && !now.IsZero() {
		return now, nil
	}
	return x.timeProvider.GetTime(ctx)
}

// serverTime 通过 hello 命令读取 MongoDB 服务端时间。
// 显式要求 primary 读，避免副本集下读到从节点时钟、把租约算歪。
func (x *MongoStorage) serverTime(ctx context.Context) (time.Time, error) {
	if x.client == nil {
		return time.Time{}, ErrMongoNotInit
	}
	return mongoServerTime(x.client, x.options.DatabaseName, ctx)
}

// Health 实现 storage.HealthCheckable：对服务器做一次 ping，验证
// 到 mongod / replset / mongos 的拓扑仍然可写可读。
//
// ping 走的是当前 client 的连接池，不制造额外会话；失败时直接返回底层错误，
// 运维能从 /health 看到「连接被拒」「primary 丢失」这类原因。
func (x *MongoStorage) Health(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if x.client == nil {
		return fmt.Errorf("mongodb storage not initialized (client is nil), check Init")
	}
	if err := x.client.Ping(ctx, nil); err != nil {
		return fmt.Errorf("mongodb storage health probe failed: %w", err)
	}
	return nil
}

func (x *MongoStorage) Close(ctx context.Context) error {
	// 漏洞修复：原只把 x.session 置 nil，未调 session.EndSession()，导致 mongo server-side session
	// 资源泄漏（每次 NewMongoStorage 产生一个未关闭的 session）。session 虽未用于事务（CAS 靠单语句
	// 原子性），但仍需显式结束以释放服务端资源。
	if x.session != nil {
		x.session.EndSession(ctx)
		x.session = nil
	}
	// 连接由 ConnectionManager 管理，Storage 只清空引用
	x.collection = nil
	x.database = nil
	x.client = nil
	return nil
}

func (x *MongoStorage) List(ctx context.Context) (iterator.Iterator[*storage.LockInformation], error) {
	cursor, err := mongoFind(x.collection, ctx, bson.M{})
	if err != nil {
		return nil, err
	}
	return NewListMongoLockIterator(cursor), nil
}

func (x *MongoStorage) Watch(ctx context.Context, lockId string) (<-chan *storage.LockInformation, error) {
	return storage.NewPollingLockWatcher(x, 500*time.Millisecond).Watch(ctx, lockId)
}

// ------------------------------------------------ ---------------------------------------------------------------------

// MongoLock 锁在Mongo中存储的结构
type MongoLock struct {

	// 锁的ID，这个字段是一个唯一字段，这个字段会作为Mongo中的Collection的主键字段，保证同一个锁同时只会存在一个
	ID string `bson:"_id"`

	// 锁的当前持有者的ID
	OwnerId string `bson:"owner_id"`

	// 锁的版本，每次修改都会增加1
	Version storage.Version `bson:"version"`

	// 锁的json信息，存储着更上层的通用的锁的信息，这里只需要认为它是一个字符串就可以了
	LockJsonString string `bson:"lock_json_string"`
}

// ------------------------------------------------ ---------------------------------------------------------------------
