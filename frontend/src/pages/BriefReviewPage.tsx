import { useEffect, useState } from 'react';
import { Alert, Button, Card, List, Progress, Space, Spin, Tag, Typography, message } from 'antd';
import { Link, useParams, useNavigate } from 'react-router-dom';
import { confirmBrief, getBrief, getRequirements } from '../api/client';
import type { Brief, Requirement } from '../types';

const isExtracting = (brief: Brief) => brief.status === 'uploaded' || brief.status === 'extracting';

function extractionError(brief: Brief) {
  if (brief.reason_codes.includes('ML_TIMEOUT')) return 'Сервис анализа не успел обработать ТЗ.';
  if (brief.reason_codes.includes('ML_SCHEMA_INVALID')) return 'Сервис анализа вернул требования, которые не прошли проверку.';
  return 'Сервис анализа ТЗ временно недоступен.';
}

export default function BriefReviewPage() {
  const { briefId = '' } = useParams();
  const navigate = useNavigate();
  const [brief, setBrief] = useState<Brief | null>(null);
  const [items, setItems] = useState<Requirement[] | null>(null);
  const [loadError, setLoadError] = useState('');
  const [reload, setReload] = useState(0);
  const [confirming, setConfirming] = useState(false);

  useEffect(() => {
    let active = true;
    let timer: ReturnType<typeof setTimeout>;
    setBrief(null);
    setItems(null);
    setLoadError('');

    const checkBrief = async () => {
      try {
        const status = await getBrief(briefId);
        if (!active) return;
        if (!status) {
          setLoadError('ТЗ не найдено');
          return;
        }
        setBrief(status);
        if (isExtracting(status)) {
          timer = setTimeout(checkBrief, 1500);
        } else if (status.status !== 'failed') {
          const requirements = await getRequirements(briefId);
          if (active) setItems(requirements);
        }
      } catch (error) {
        if (active) setLoadError(error instanceof Error ? error.message : 'Не удалось загрузить ТЗ');
      }
    };

    void checkBrief();
    return () => {
      active = false;
      clearTimeout(timer);
    };
  }, [briefId, reload]);

  const confirmAndConfigure = async () => {
    setConfirming(true);
    try {
      await confirmBrief(briefId);
      message.success('Требования подтверждены');
      navigate(`/runs/config/${briefId}`);
    } catch (error) {
      message.error(error instanceof Error ? error.message : 'Не удалось подтвердить требования');
    } finally {
      setConfirming(false);
    }
  };

  let content;
  if (loadError) {
    content = <Alert type="error" showIcon message={loadError} action={<Button onClick={() => setReload(reload + 1)}>Обновить</Button>} />;
  } else if (brief?.status === 'failed') {
    content = <Alert type="error" showIcon message={extractionError(brief)} action={<Link to="/briefs">Загрузить заново</Link>} />;
  } else if (!items) {
    content = (
      <Card>
        <Space role="status">
          <Spin size="small" />
          {brief && isExtracting(brief) ? 'Извлекаем требования из ТЗ' : 'Загружаем ТЗ'}
        </Space>
      </Card>
    );
  } else {
    content = (
      <Card extra={<Button type="primary" onClick={confirmAndConfigure} loading={confirming}>Подтвердить и настроить расчёт</Button>}>
        <List
          dataSource={items}
          locale={{ emptyText: 'Требования не найдены' }}
          renderItem={(r) => (
            <List.Item>
              <List.Item.Meta
                title={`${r.role.name_ru} — ${r.competency_name_ru}`}
                description={r.evidence.map((e) => `«${e.quote}»`).join('; ')}
              />
              <Space>
                <Progress type="circle" size={42} percent={Math.round(r.confidence * 100)} />
                <Tag>{r.criticality}</Tag>
              </Space>
            </List.Item>
          )}
        />
      </Card>
    );
  }

  return (
    <Space direction="vertical" size="large" style={{ width: '100%' }}>
      <Typography.Title level={2}>Проверка требований</Typography.Title>
      {content}
    </Space>
  );
}
