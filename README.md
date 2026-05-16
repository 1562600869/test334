# 多租户SaaS基础框架

一个使用Go标准库构建的轻量级多租户SaaS框架，提供完整的租户隔离和管理能力。

## 功能特性

### 1. 租户管理
- **创建租户**: `POST /tenants` - 创建新租户，自动分配租户ID和API密钥
- **获取租户**: `GET /tenants/:id` - 获取租户详细信息
- **删除租户**: `DELETE /tenants/:id` - 软删除租户（数据保留）

### 2. 认证机制
- 所有业务接口通过 `X-Tenant-Key` 请求头进行认证
- 自动验证租户是否存在、已启用、未被删除

### 3. 数据隔离
- 每个租户的数据存储在独立的目录 `./data/{tenantId}/`
- 租户只能访问自己目录下的数据
- 路径安全检查，防止目录遍历攻击

### 4. 配额管理
- 默认存储配额：10MB
- 写操作前自动检查配额
- 超出配额返回 429 Too Many Requests

### 5. 频率限制
- 每个租户独立的令牌桶频率限制
- 默认限制：100次/分钟
- 租户之间互不影响

### 6. 租户统计
- `GET /admin/tenants/stats` - 获取所有租户统计
- 返回存储使用量、请求计数、最后活跃时间
- 需要管理员密钥（`X-Admin-Key` 请求头）

### 7. 审计日志
- 所有操作记录到 `./logs/{tenantId}.log`
- 记录时间戳、租户ID、操作、路径、方法、IP地址、成功状态

## 快速开始

### 启动服务

```bash
go run main.go
```

服务将在 `http://localhost:8080` 启动。

默认管理员密钥：`admin-secret-key-2024`

## API接口说明

### 租户管理

#### 创建租户
```bash
curl -X POST http://localhost:8080/tenants \
  -H "Content-Type: application/json" \
  -d '{"name": "我的第一个租户"}'
```

响应示例：
```json
{
  "id": "tabc1234",
  "apiKey": "sk_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
  "name": "我的第一个租户",
  "createdAt": "2024-01-01T12:00:00Z",
  "disabled": false,
  "deleted": false,
  "quota": 10485760,
  "rateLimit": 100
}
```

#### 获取租户信息
```bash
curl http://localhost:8080/tenants/{tenantId}
```

#### 删除租户（软删除）
```bash
curl -X DELETE http://localhost:8080/tenants/{tenantId}
```

### 业务数据API

使用租户的 `apiKey` 作为 `X-Tenant-Key` 请求头。

#### 写入数据
```bash
curl -X POST http://localhost:8080/api/users.json \
  -H "X-Tenant-Key: {apiKey}" \
  -H "Content-Type: application/json" \
  -d '[{"id": 1, "name": "张三"}]'
```

#### 读取数据
```bash
curl http://localhost:8080/api/users.json \
  -H "X-Tenant-Key: {apiKey}"
```

#### 列出目录
```bash
curl http://localhost:8080/api/ \
  -H "X-Tenant-Key: {apiKey}"
```

#### 删除数据
```bash
curl -X DELETE http://localhost:8080/api/users.json \
  -H "X-Tenant-Key: {apiKey}"
```

### 管理员统计

```bash
curl http://localhost:8080/admin/tenants/stats \
  -H "X-Admin-Key: admin-secret-key-2024"
```

响应示例：
```json
[
  {
    "tenantId": "tabc1234",
    "tenantName": "我的第一个租户",
    "storageUsed": 1234,
    "storageQuota": 10485760,
    "requestCount": 15,
    "lastActiveTime": "2024-01-01T12:30:00Z",
    "disabled": false
  }
]
```

## 目录结构

```
.
├── main.go              # 主程序
├── data/                # 数据目录
│   ├── tenants.json     # 租户配置文件
│   ├── {tenantId1}/     # 租户1数据目录
│   └── {tenantId2}/     # 租户2数据目录
└── logs/                # 日志目录
    ├── {tenantId1}.log  # 租户1审计日志
    └── {tenantId2}.log  # 租户2审计日志
```

## 配置说明

| 配置项 | 默认值 | 说明 |
|--------|--------|------|
| defaultQuota | 10MB | 默认存储配额 |
| defaultRateLimit | 100 | 默认每分钟请求限制 |
| adminKey | admin-secret-key-2024 | 管理员密钥 |

## 注意事项

1. 生产环境请修改默认管理员密钥
2. 所有数据以JSON文件形式存储在本地磁盘
3. 频率限制在服务重启后会重置
4. 统计数据仅在服务运行期间保存在内存

## 许可证

MIT License