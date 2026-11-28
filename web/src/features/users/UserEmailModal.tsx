import { Alert, Form, Input, Modal } from 'antd';
import { useEffect, useState } from 'react';

import { api } from '../../api/client';
import type { components } from '../../api/schema';
import ApiErrorAlert from '../../components/admin/ApiErrorAlert';
import {
  ApiRequestError,
  failureFromError,
  makeFailure,
  toApiFailure,
  writeHeaders,
  type ApiFailure,
} from '../../components/admin/apiError';
import { message } from '../../components/antdMessage';
import { canSubmitEmailChange, type User } from './usersView';

type UserUpdate = components['schemas']['UserUpdate'];

interface UserEmailFormValues {
  email: string;
}

interface UserEmailModalProps {
  open: boolean;
  user: User | null;
  onClose: () => void;
  onSaved: (user: User) => void;
}

/**
 * 修改邮箱（PATCH /api/users/:id 的 email 字段，契约 12.8）。
 *
 * 只对 operator/auditor 开放（admin/approver 的登记邮箱是密码重置通道，
 * 服务端冻结：403 EMAIL_IMMUTABLE）。换绑成功后服务端吊销该账号全部
 * 会话、作废待处理审批与已批准的终端授权，旧邮箱收到变更通知——提示
 * 必须把这些后果说清。
 */
export default function UserEmailModal({ open, user, onClose, onSaved }: UserEmailModalProps) {
  const [form] = Form.useForm<UserEmailFormValues>();
  const [failure, setFailure] = useState<ApiFailure | null>(null);
  const [submitting, setSubmitting] = useState(false);
  // 提交守卫（审批减负批）：弹窗预填现邮箱，直接点保存会提交相同值——
  // 后端是空操作（不吊销会话），旧实现却显示「会话已被吊销、审批已作
  // 废」的误导反馈。与 UserRoleModal 的「角色未变化」守卫同构：值未变化
  // 时禁用保存按钮且不渲染护栏提示。
  const emailValue = Form.useWatch('email', form) ?? user?.email ?? '';
  const guard = user
    ? canSubmitEmailChange(user, emailValue)
    : { allowed: false, reason: '未选择用户' };

  // 与 UserRoleModal 同因：Form store 在弹窗关闭后不清空，先开 A 再开 B
  // 会残留 A 的邮箱，每次打开或目标变化都显式回填。
  useEffect(() => {
    if (!open) {
      return;
    }
    form.resetFields();
    form.setFieldsValue({ email: user?.email ?? '' });
  }, [open, user?.id, user?.email, form]);

  const close = () => {
    if (submitting) {
      return;
    }
    setFailure(null);
    onClose();
  };

  const submit = async (values: UserEmailFormValues) => {
    if (!user || !guard.allowed) {
      return;
    }
    setSubmitting(true);
    setFailure(null);
    try {
      const body: UserUpdate = { email: values.email.trim() };
      const { data, error, response } = await api.PATCH('/api/users/{id}', {
        params: { path: { id: user.id }, header: writeHeaders() },
        body,
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      if (!data) {
        throw new ApiRequestError(makeFailure('INTERNAL', 'empty user response'));
      }
      message.success(
        `已更新 ${user.username} 的邮箱：该账号的所有会话已被吊销、待处理的审批已作废，其旧邮箱会收到一封变更通知`,
      );
      onSaved(data);
      onClose();
    } catch (error) {
      setFailure(failureFromError(error));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <Modal
      open={open}
      title={user ? `修改邮箱 · ${user.username}` : '修改邮箱'}
      okText="保存"
      cancelText="取消"
      okButtonProps={{ disabled: !guard.allowed }}
      confirmLoading={submitting}
      onOk={() => form.submit()}
      onCancel={close}
      destroyOnHidden
      centered
    >
      {failure ? <ApiErrorAlert failure={failure} /> : null}
      <Alert
        type="warning"
        showIcon
        style={{ marginBottom: 16 }}
        title="换绑邮箱会立即影响该账号"
        description="该账号的所有会话会被吊销、待处理的审批会作废，其旧邮箱会收到一封变更通知；密码重置链接之后发送到新邮箱。"
      />
      {/* 与 UserRoleModal 同构：非「邮箱未变化」的守卫原因展示为提示；
          「邮箱未变化」只禁用保存（避免一行恒驻的噪音）。 */}
      {guard.reason && guard.reason !== '邮箱未变化' ? (
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 16 }}
          title={guard.reason}
          description="服务端会拒绝该操作；如需更换邮箱，请先停用该账号后重新创建。"
        />
      ) : null}
      <Form
        key={user?.id ?? 'no-user'}
        form={form}
        layout="vertical"
        requiredMark={false}
        initialValues={{ email: user?.email }}
        onFinish={(values) => {
          setFailure(null);
          void submit(values);
        }}
      >
        <Form.Item
          name="email"
          label="新邮箱"
          rules={[
            { required: true, message: '请输入新邮箱' },
            { type: 'email', message: '邮箱格式不正确' },
            { max: 254, message: '邮箱最长 254 个字符' },
          ]}
        >
          <Input autoComplete="off" maxLength={254} placeholder="重置链接将发送到该邮箱" />
        </Form.Item>
      </Form>
    </Modal>
  );
}
