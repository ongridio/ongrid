// FR-802 回归：现场拍照入口 / 语音转文字降级提示 / 离线队列携带照片。
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { describe, expect, it } from 'vitest';
import { render, screen } from '@testing-library/react';
import { server } from '@/test/msw-server';
import H5Report, { MAX_REPORT_PHOTOS, offlineReportPayload } from './H5Report';

describe('H5Report FR-802 photo & voice', () => {
  it('offlineReportPayload 透传 photos（离线补传不丢照片）', () => {
    const photo = { data_url: 'data:image/jpeg;base64,AAAA', captured_at: '2026-12-16T00:00:00+08:00' };
    const payload = offlineReportPayload({
      client_op_id: 'op-1',
      resource_code: 'HF-RSU-001',
      fault_type: 'camera',
      description: '黑屏',
      queued_at: Date.parse('2026-12-16T00:00:00+08:00'),
      photos: [photo],
    });
    expect(payload.photos).toEqual([photo]);
    expect(payload.client_reported_at).toBe(new Date('2026-12-16T00:00:00+08:00').toISOString());
  });

  it('渲染拍照入口（最多 3 张）与语音不可用时的提示', async () => {
    server.use(
      http.get('/api/v1/mechops/h5/reports/preview', () =>
        HttpResponse.json({ resource_code: 'HF-RSU-001', device_name: 'RSU', existing_orders: [] })
      )
    );
    render(
      <MemoryRouter initialEntries={['/mechops/h5/devices/HF-RSU-001/report']}>
        <Routes>
          <Route path="/mechops/h5/devices/:code/report" element={<H5Report />} />
        </Routes>
      </MemoryRouter>
    );
    const photoBtn = await screen.findByTestId('h5-photo-btn');
    expect(photoBtn).toBeInTheDocument();
    expect(MAX_REPORT_PHOTOS).toBe(3);
    const input = screen.getByTestId('h5-photo-input') as HTMLInputElement;
    expect(input.type).toBe('file');
    expect(input.accept).toBe('image/*');
    // jsdom 没有 SpeechRecognition：应给出明确降级提示而不是留空白。
    expect(screen.getByText(/语音输入|语音转文字|Voice input/i)).toBeInTheDocument();
  });
});
