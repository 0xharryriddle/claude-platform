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

export type Usage = { input_tokens?: number; output_tokens?: number; cache_read_input_tokens?: number };

export type Meta = { metrics: Metrics; usage?: Usage; stopReason?: string; events: StreamEvent[]; target: string };

export type Message = {
  id: string;
  role: 'user' | 'assistant';
  text: string;
  parentId: string | null;
  childrenIds: string[];
  createdAt: number;
  meta?: Meta;
};

export type History = { messages: Record<string, Message>; currentId: string | null };

export type Chat = {
  id: string;
  title: string;
  target: string;
  model: string;
  system: string;
  maxTokens: number;
  updatedAt: number;
  history: History;
};

export type State = { version: 1; chats: Record<string, Chat> };
