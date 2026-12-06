import http from 'k6/http';
import { check } from 'k6';

export const options = {
  vus: 5,
  duration: '15m',
};

export default function () {
  const res = http.get('http://gateway:8080/work');
  check(res, { 'status 200': (r) => r.status === 200 });
}