<script lang="ts" setup>
import type { CaddyWafSourceApi } from '#/api/caddy/source';

import { computed, reactive, ref } from 'vue';

import { useQueryClient } from '@tanstack/vue-query';

import {
  Alert,
  Button,
  Card,
  Form,
  FormItem,
  Input,
  InputPassword,
  message,
  Modal,
  Select,
  Space,
  Spin,
  Switch,
  Table,
  Tag,
  Tooltip,
  Upload,
} from 'antdv-next';

import {
  checkWafEngineUpdateApi,
  checkWafSourceApi,
  createWafSourceApi,
  deleteWafSourceApi,
  getWafEngineStatusApi,
  getWafSourceListApi,
  syncWafSourceApi,
  updateWafSourceApi,
  uploadWafPackageApi,
} from '#/api/caddy/source';
import { withListDetailErrorMode } from '#/api/list-detail';
import { invalidateListDetailQueries } from '#/api/list-detail-mutation';
import { qk } from '#/api/query-keys';
import { useListDetailQuery } from '#/composables/use-list-detail-query';
import { apiErrorMessage } from '#/utils/api-error-message';

/**
 * WAF 来源卡：维护规则源、Coraza 引擎版本检查与离线规则包上传激活。
 */
defineOptions({ name: 'WafSourcesCard' });

const queryClient = useQueryClient();

const kindOptions = [
  { label: 'CRS 规则集 (crs)', value: 'crs' },
  { label: 'Coraza 引擎 (coraza_engine)', value: 'coraza_engine' },
];

const authTypeOptions = [
  { label: '无认证 (none)', value: 'none' },
  { label: 'Token (token)', value: 'token' },
  { label: 'Basic (basic)', value: 'basic' },
];

const kindLabels: Record<string, string> = {
  crs: 'CRS 规则集',
  coraza_engine: 'Coraza 引擎',
};

// ---------- Coraza 引擎版本状态 ----------
const {
  data: engineStatus,
  loading: engineLoading,
  errorMessage: engineError,
  refetch: refetchEngineStatus,
} = useListDetailQuery({
  queryKey: qk.caddy.wafEngine(),
  queryFn: () => getWafEngineStatusApi(withListDetailErrorMode()),
  errorFallback: '加载 Coraza 引擎状态失败',
});

const checkingEngine = ref(false);
async function handleCheckEngine() {
  checkingEngine.value = true;
  try {
    await checkWafEngineUpdateApi();
    message.success('引擎版本检查完成');
    await invalidateListDetailQueries(queryClient, qk.caddy.wafEngine());
    await refetchEngineStatus();
  } catch (error) {
    message.error(apiErrorMessage(error, '检查引擎更新失败'));
  } finally {
    checkingEngine.value = false;
  }
}

// ---------- WAF 源列表 ----------
const {
  data: sourcesData,
  loading,
  errorMessage,
  refetch,
} = useListDetailQuery({
  queryKey: qk.caddy.source(),
  queryFn: () => getWafSourceListApi(withListDetailErrorMode()),
  errorFallback: '加载 WAF 源失败',
});

const dataSource = computed(() => sourcesData.value ?? []);

const columns = [
  { title: 'ID', dataIndex: 'id', key: 'id', width: 65 },
  { title: '名称', dataIndex: 'name', key: 'name', width: 160, ellipsis: true },
  { title: '类型', dataIndex: 'kind', key: 'kind', width: 120 },
  { title: 'URL', dataIndex: 'url', key: 'url', ellipsis: true },
  { title: '最近版本', dataIndex: 'lastRelease', key: 'lastRelease', width: 120 },
  { title: '最近检查', dataIndex: 'lastCheckedAt', key: 'lastCheckedAt', width: 165 },
  { title: '启用', dataIndex: 'enabled', key: 'enabled', width: 80 },
  { title: '异常/状态', dataIndex: 'lastError', key: 'lastError', width: 110 },
  { title: '操作', key: 'actions', width: 310, fixed: 'right' as const },
];

// ---------- 新增/编辑源弹窗 ----------
const modalVisible = ref(false);
const modalSubmitting = ref(false);
const modalTitle = ref('新增源');
const editingId = ref<null | number>(null);
const formState = reactive({
  name: '',
  kind: 'crs',
  url: '',
  checksumUrl: '',
  proxyUrl: '',
  authType: 'none',
  authSecret: '',
  schedule: '',
  enabled: true,
  autoCheck: true,
  autoDownload: true,
  autoActivate: false,
});

function handleAdd() {
  editingId.value = null;
  modalTitle.value = '新增源';
  Object.assign(formState, {
    name: '',
    kind: 'crs',
    url: '',
    checksumUrl: '',
    proxyUrl: '',
    authType: 'none',
    authSecret: '',
    schedule: '',
    enabled: true,
    autoCheck: true,
    autoDownload: true,
    autoActivate: false,
  });
  modalVisible.value = true;
}

function handleEdit(record: CaddyWafSourceApi.WafSource) {
  editingId.value = record.id;
  modalTitle.value = '编辑源';
  Object.assign(formState, {
    name: record.name ?? '',
    kind: record.kind || record.type || 'crs',
    url: record.url ?? '',
    checksumUrl: record.checksumUrl ?? '',
    proxyUrl: record.proxyUrl ?? '',
    authType: record.authType || 'none',
    // 编辑回填不暴露后端已保存密钥，留空提交时由 API 省略以保留原值
    authSecret: '',
    schedule: record.schedule ?? '',
    enabled: record.enabled ?? true,
    autoCheck: record.autoCheck ?? true,
    autoDownload: record.autoDownload ?? true,
    autoActivate: record.autoActivate ?? false,
  });
  modalVisible.value = true;
}

async function handleModalOk() {
  const name = formState.name.trim();
  if (!name) {
    message.warning('请输入源名称');
    return;
  }
  modalSubmitting.value = true;
  try {
    const payload: CaddyWafSourceApi.WafSourceWrite = {
      name,
      kind: formState.kind,
      type: formState.kind,
      url: formState.url.trim(),
      checksumUrl: formState.checksumUrl.trim(),
      proxyUrl: formState.proxyUrl.trim(),
      authType: formState.authType,
      authSecret: formState.authType === 'none' ? undefined : formState.authSecret,
      schedule: formState.schedule.trim(),
      enabled: formState.enabled,
      autoCheck: formState.autoCheck,
      autoDownload: formState.autoDownload,
      autoActivate: formState.autoActivate,
    };
    if (editingId.value) {
      await updateWafSourceApi(editingId.value, payload);
      message.success('更新成功');
    } else {
      await createWafSourceApi(payload);
      message.success('创建成功');
    }
    modalVisible.value = false;
    await invalidateListDetailQueries(queryClient, qk.caddy.source());
    await refetch();
  } catch (error) {
    message.error(apiErrorMessage(error, '操作失败'));
  } finally {
    modalSubmitting.value = false;
  }
}

function handleDelete(record: CaddyWafSourceApi.WafSource) {
  Modal.confirm({
    title: '确认删除',
    content: `确定删除「${record.name ?? record.id}」？`,
    async onOk() {
      try {
        await deleteWafSourceApi(record.id);
        message.success('删除成功');
        await invalidateListDetailQueries(queryClient, qk.caddy.source());
        await refetch();
      } catch (error) {
        message.error(apiErrorMessage(error, '删除失败'));
      }
    },
  });
}

// ---------- 检查更新与同步激活 ----------
const checkingId = ref<null | number>(null);
async function handleCheck(record: CaddyWafSourceApi.WafSource) {
  checkingId.value = record.id;
  try {
    await checkWafSourceApi(record.id);
    message.success('检查更新完成');
    await invalidateListDetailQueries(queryClient, qk.caddy.source());
    await refetch();
  } catch (error) {
    message.error(apiErrorMessage(error, '检查更新失败'));
    // 检查失败时后端也会写入 lastError 与 lastCheckedAt，刷新列表以展示异常原因
    await invalidateListDetailQueries(queryClient, qk.caddy.source());
    await refetch();
  } finally {
    checkingId.value = null;
  }
}

/** 下载规则包并激活，激活后 /config/security/active 才会有规则文件 */
const syncingId = ref<null | number>(null);
async function handleSync(record: CaddyWafSourceApi.WafSource) {
  syncingId.value = record.id;
  try {
    await syncWafSourceApi(record.id, true);
    message.success('同步并激活成功');
    await Promise.all([
      invalidateListDetailQueries(queryClient, qk.caddy.source()),
      invalidateListDetailQueries(queryClient, qk.caddy.config()),
    ]);
    await refetch();
  } catch (error) {
    message.error(apiErrorMessage(error, '同步失败'));
  } finally {
    syncingId.value = null;
  }
}

// ---------- 离线上传规则包弹窗 ----------
const uploadModalVisible = ref(false);
const uploadSubmitting = ref(false);
const uploadResetKey = ref(0);
const uploadFile = ref<File | null>(null);
const uploadForm = reactive({
  version: '',
  checksum: '',
  activateNow: true,
});

function openUploadModal() {
  uploadFile.value = null;
  uploadForm.version = '';
  uploadForm.checksum = '';
  uploadForm.activateNow = true;
  uploadResetKey.value += 1;
  uploadModalVisible.value = true;
}

function beforePackageUpload(file: File) {
  const lowerName = file.name.toLowerCase();
  if (!lowerName.endsWith('.tar.gz') && !lowerName.endsWith('.zip')) {
    message.warning('仅支持 .tar.gz 或 .zip 格式的规则包');
    return false;
  }
  uploadFile.value = file;
  return false;
}

function removePackageFile() {
  uploadFile.value = null;
}

async function handleUploadOk() {
  if (!uploadFile.value) {
    message.warning('请选择规则包文件');
    return;
  }
  const version = uploadForm.version.trim();
  if (!version) {
    message.warning('请输入版本号');
    return;
  }
  uploadSubmitting.value = true;
  try {
    const formData = new FormData();
    formData.append('file', uploadFile.value);
    formData.append('kind', 'crs');
    formData.append('version', version);
    const checksum = uploadForm.checksum.trim();
    if (checksum) {
      formData.append('checksum', checksum);
    }
    formData.append('activateNow', String(uploadForm.activateNow));

    await uploadWafPackageApi(formData);
    message.success(uploadForm.activateNow ? '规则包已上传并激活' : '规则包已上传');
    uploadModalVisible.value = false;
    await invalidateListDetailQueries(queryClient, qk.caddy.source());
    if (uploadForm.activateNow) {
      await invalidateListDetailQueries(queryClient, qk.caddy.config());
    }
    await refetch();
  } catch (error) {
    message.error(apiErrorMessage(error, '上传规则包失败'));
  } finally {
    uploadSubmitting.value = false;
  }
}
</script>

<template>
  <Card title="WAF 来源" variant="borderless">
    <template #extra>
      <Space>
        <Button @click="openUploadModal">离线上传规则包</Button>
        <Button type="primary" @click="handleAdd">新增源</Button>
      </Space>
    </template>

    <!-- Coraza 引擎版本状态条 -->
    <Spin :spinning="engineLoading">
      <div class="engine-status-bar mb-4">
        <div class="engine-status-info">
          <span class="engine-status-label">Coraza 引擎当前版本：</span>
          <Tag color="cyan">{{ engineStatus?.currentVersion || '未知' }}</Tag>
          <span class="engine-status-label">最新版本：</span>
          <Tag v-if="engineStatus?.latestVersion" :color="engineStatus.canUpgrade ? 'orange' : 'green'">
            {{ engineStatus.latestVersion }}
            <template v-if="engineStatus.canUpgrade">（可升级）</template>
          </Tag>
          <Tag v-else color="default">未获取</Tag>
          <span v-if="engineStatus?.checkedAt" class="engine-status-meta">
            最近检查：{{ engineStatus.checkedAt }}
          </span>
          <span v-if="engineStatus?.message" class="engine-status-meta">
            {{ engineStatus.message }}
          </span>
          <span v-if="engineError" class="engine-status-error">{{ engineError }}</span>
        </div>
        <Button size="small" :loading="checkingEngine" @click="handleCheckEngine">
          检查引擎更新
        </Button>
      </div>
    </Spin>

    <Alert
      v-if="errorMessage"
      class="mb-4"
      type="error"
      show-icon
      :message="errorMessage"
    />
    <Alert
      v-else
      class="mb-4"
      type="info"
      :show-icon="true"
      message="规则源维护 CRS 规则包来源；「同步并激活」会下载规则包、重构规则布局并热加载 Caddy。"
    />

    <Table
      :columns="columns"
      :data-source="dataSource"
      :loading="loading"
      :scroll="{ x: 1120 }"
      row-key="id"
      size="middle"
    >
      <template #bodyCell="{ column, record }">
        <template v-if="column.key === 'kind'">
          <Tag color="blue">
            {{ kindLabels[record.kind || record.type || ''] || record.kind || record.type || '-' }}
          </Tag>
        </template>
        <template v-else-if="column.key === 'lastRelease'">
          {{ record.lastRelease || '-' }}
        </template>
        <template v-else-if="column.key === 'lastCheckedAt'">
          {{ record.lastCheckedAt || '-' }}
        </template>
        <template v-else-if="column.key === 'enabled'">
          <Tag :color="record.enabled ? 'green' : 'default'">
            {{ record.enabled ? '启用' : '停用' }}
          </Tag>
        </template>
        <template v-else-if="column.key === 'lastError'">
          <Tooltip v-if="record.lastError" :title="record.lastError">
            <Tag color="error">异常</Tag>
          </Tooltip>
          <Tag v-else :color="record.lastCheckedAt ? 'success' : 'default'">
            {{ record.lastCheckedAt ? '正常' : '未检查' }}
          </Tag>
        </template>
        <template v-else-if="column.key === 'actions'">
          <Space :size="6">
            <Button
              size="small"
              :loading="checkingId === record.id"
              class="table-action-btn"
              @click="handleCheck(record as CaddyWafSourceApi.WafSource)"
            >
              检查更新
            </Button>
            <Button
              size="small"
              type="primary"
              :loading="syncingId === record.id"
              class="table-action-btn"
              @click="handleSync(record as CaddyWafSourceApi.WafSource)"
            >
              同步并激活
            </Button>
            <Button
              size="small"
              class="table-action-btn"
              @click="handleEdit(record as CaddyWafSourceApi.WafSource)"
            >
              编辑
            </Button>
            <Button
              size="small"
              danger
              class="table-action-btn table-action-btn--danger"
              @click="handleDelete(record as CaddyWafSourceApi.WafSource)"
            >
              删除
            </Button>
          </Space>
        </template>
      </template>
    </Table>

    <!-- 新增/编辑源弹窗 -->
    <Modal
      :open="modalVisible"
      :title="modalTitle"
      :confirm-loading="modalSubmitting"
      :width="620"
      @cancel="modalVisible = false"
      @ok="handleModalOk"
    >
      <Form
        :label-col="{ span: 6 }"
        :wrapper-col="{ span: 16 }"
        style="margin-top: 16px"
      >
        <FormItem label="名称" required>
          <Input v-model:value="formState.name" placeholder="源名称" />
        </FormItem>
        <FormItem label="类型">
          <Select v-model:value="formState.kind" :options="kindOptions" />
        </FormItem>
        <FormItem label="启用">
          <Switch v-model:checked="formState.enabled" />
        </FormItem>
        <FormItem label="URL">
          <Input v-model:value="formState.url" placeholder="仅支持 HTTPS 地址" />
        </FormItem>
        <FormItem label="Checksum URL">
          <Input
            v-model:value="formState.checksumUrl"
            placeholder="可选，SHA256 校验文件地址"
          />
        </FormItem>
        <FormItem label="代理地址">
          <Input
            v-model:value="formState.proxyUrl"
            placeholder="可选，如 http://127.0.0.1:7890"
          />
        </FormItem>
        <FormItem label="认证方式">
          <Select v-model:value="formState.authType" :options="authTypeOptions" />
        </FormItem>
        <FormItem v-if="formState.authType !== 'none'" label="认证密钥">
          <InputPassword
            v-model:value="formState.authSecret"
            :placeholder="editingId ? '留空则保持原有密钥不变' : '请输入认证 Token 或 Basic 凭据'"
          />
        </FormItem>
        <FormItem label="Cron 调度">
          <Input
            v-model:value="formState.schedule"
            placeholder="可选，如 0 3 * * *（每日凌晨 3 点）"
          />
        </FormItem>
        <FormItem label="自动检查">
          <Switch v-model:checked="formState.autoCheck" />
        </FormItem>
        <FormItem label="自动下载">
          <Switch v-model:checked="formState.autoDownload" />
        </FormItem>
        <FormItem label="自动激活">
          <Switch v-model:checked="formState.autoActivate" />
        </FormItem>
      </Form>
    </Modal>

    <!-- 离线上传规则包弹窗 -->
    <Modal
      :open="uploadModalVisible"
      title="离线上传规则包"
      :confirm-loading="uploadSubmitting"
      @cancel="uploadModalVisible = false"
      @ok="handleUploadOk"
    >
      <Form
        :label-col="{ span: 6 }"
        :wrapper-col="{ span: 16 }"
        style="margin-top: 16px"
      >
        <FormItem label="规则包文件" required>
          <Upload
            :key="uploadResetKey"
            :before-upload="beforePackageUpload"
            :max-count="1"
            accept=".tar.gz,.zip"
            @remove="removePackageFile"
          >
            <Button>选择规则包（.tar.gz / .zip）</Button>
          </Upload>
        </FormItem>
        <FormItem label="版本号" required>
          <Input v-model:value="uploadForm.version" placeholder="如 v4.11.0" />
        </FormItem>
        <FormItem label="SHA256">
          <Input
            v-model:value="uploadForm.checksum"
            placeholder="可选，64 位十六进制 SHA256 校验值"
          />
        </FormItem>
        <FormItem label="立即激活">
          <Space>
            <Switch v-model:checked="uploadForm.activateNow" />
            <span class="upload-hint">上传完成后立即重构布局并热加载 Caddy</span>
          </Space>
        </FormItem>
      </Form>
    </Modal>
  </Card>
</template>

<style scoped>
.mb-4 {
  margin-bottom: 16px;
}

.engine-status-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 10px 14px;
  border: 1px solid hsl(var(--border));
  border-radius: 8px;
  background: hsl(var(--muted) / 35%);
}

.engine-status-info {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  font-size: 13px;
}

.engine-status-label {
  color: hsl(var(--muted-foreground));
}

.engine-status-meta {
  font-size: 12px;
  color: hsl(var(--muted-foreground));
}

.engine-status-error {
  font-size: 12px;
  color: hsl(var(--destructive));
}

.upload-hint {
  font-size: 12px;
  color: hsl(var(--muted-foreground));
}
</style>
