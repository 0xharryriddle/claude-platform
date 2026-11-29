export type StreamEvent = { type: string; data: any };

export type Outcome = 'ok' | 'http_error' | 'stream_error' | 'broken' | 'stopped' | 'network_error';

export type Metrics = {
  requestStart: number;
  firstByte?: number;
  firstToken?: number;
  end?: number;
  status?: number;
  headers: Record<string, string>;
  serverTiming: Record<string, number>;
  outcome?: Outcome;
  error?: { type: string; message: string };
};
